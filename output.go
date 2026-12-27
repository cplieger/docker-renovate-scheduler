package main

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"unicode/utf8"
)

const (
	outputMsg = "renovate output"
	// outputPart is the most of one worker line a record carries; a longer
	// line goes out in records numbered by part, each cut at a rune start.
	outputPart = 64 << 10
	redacted   = "[redacted]"
)

// workerOutput records each line the worker prints as the line value of a
// record, a long one as numbered parts, so no worker line reads as one of
// drs's own records. It marks every
// occurrence of every needle on the bytes as printed and records a part only
// once no occurrence still to arrive can touch it. scheduler's Wait returns
// only after its copy's last Write, so flush after Wait needs no lock.
type workerOutput struct {
	ctx     context.Context
	render  *slog.Logger // nil without needles
	needles [][]byte
	buf     []byte
	// hit flags each byte of buf that an occurrence covers. It survives a cut,
	// so an occurrence that began in a part already recorded still covers its
	// bytes that are not.
	hit   []bool
	view  bytes.Buffer // render's output
	level slog.Level
	// hold is how much of an unfinished line stays buffered past a part: the
	// longest needle less one, so every occurrence that touches the part is
	// whole in buf, and a rune more, so the part never ends inside one.
	hold int
	part int // parts of the current line already recorded
}

// newWorkerOutput replaces each non-empty needle, a credential in one form
// the worker may print it in (needlesFor). It records at the lowest level
// drs's handler writes, so drs drops no line the worker chose to print: the
// worker filters its own output by the LOG_LEVEL it is given.
func newWorkerOutput(ctx context.Context, needles ...string) *workerOutput {
	w := &workerOutput{ctx: ctx, level: slog.LevelError, hold: utf8.UTFMax}
	for _, l := range [...]slog.Level{slog.LevelWarn, slog.LevelInfo, slog.LevelDebug} {
		if slog.Default().Enabled(ctx, l) {
			w.level = l
		}
	}
	for _, n := range needles {
		if n != "" {
			w.needles = append(w.needles, []byte(n))
			w.hold = max(w.hold, len(n)-1+utf8.UTFMax)
		}
	}
	if len(w.needles) > 0 {
		w.render = slog.New(slog.NewTextHandler(&w.view, &slog.HandlerOptions{ReplaceAttr: attrsOnly}))
	}
	return w
}

func (w *workerOutput) Write(p []byte) (int, error) {
	n := len(p)
	for {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			break
		}
		w.add(p[:i])
		w.mark()
		w.finish()
		p = p[i+1:]
	}
	w.add(p)
	if len(w.buf) >= outputPart+w.hold {
		w.mark()
		done := 0
		for len(w.buf)-done >= outputPart+w.hold {
			end := done + partEnd(w.buf[done:])
			w.record(w.buf[done:end], w.hit[done:end])
			done = end
		}
		w.buf = w.buf[:copy(w.buf, w.buf[done:])]
		w.hit = w.hit[:copy(w.hit, w.hit[done:])]
	}
	return n, nil
}

// flush records an unfinished last line. Its tail is marked where it begins a
// needle, since a worker stopped part way through printing a secret leaves a
// piece no occurrence covers.
func (w *workerOutput) flush() {
	if len(w.buf) > 0 || w.part > 0 {
		w.mark()
		for _, n := range w.needles {
			w.markPrefixTail(n)
		}
		w.finish()
	}
}

// markPrefixTail flags the longest tail of buf that is a proper prefix of n.
func (w *workerOutput) markPrefixTail(n []byte) {
	for k := min(len(n)-1, len(w.buf)); k > 0; k-- {
		if bytes.HasSuffix(w.buf, n[:k]) {
			for i := len(w.buf) - k; i < len(w.buf); i++ {
				w.hit[i] = true
			}
			return
		}
	}
}

func (w *workerOutput) add(b []byte) {
	from := len(w.hit)
	w.buf = append(w.buf, b...)
	w.hit = slices.Grow(w.hit, len(b))[:len(w.buf)]
	clear(w.hit[from:])
}

// mark flags every byte of buf that an occurrence of a needle covers,
// overlapping occurrences included.
func (w *workerOutput) mark() {
	for _, n := range w.needles {
		marked := 0
		for from := 0; ; {
			i := bytes.Index(w.buf[from:], n)
			if i < 0 {
				break
			}
			start := from + i
			// Starting past the bytes already flagged writes each byte once,
			// however often a self-overlapping needle matches.
			for k := max(start, marked); k < start+len(n); k++ {
				w.hit[k] = true
			}
			marked, from = start+len(n), start+1
		}
	}
}

// finish records the rest of a line: one record when it fits and none of it
// went out yet, else its remaining parts.
func (w *workerOutput) finish() {
	if w.part == 0 && len(w.buf) <= outputPart {
		slog.Log(w.ctx, w.level, outputMsg, "line", w.value(w.buf, w.hit, 0))
	} else {
		for done := 0; done < len(w.buf); {
			end := done + partEnd(w.buf[done:])
			w.record(w.buf[done:end], w.hit[done:end])
			done = end
		}
	}
	w.buf, w.hit, w.part = w.buf[:0], w.hit[:0], 0
}

func (w *workerOutput) record(part []byte, hit []bool) {
	w.part++
	slog.Log(w.ctx, w.level, outputMsg, "line", w.value(part, hit, w.part), "part", w.part)
}

// value is b with each run of hit bytes replaced by one mark. A value that
// still holds a needle, or whose record, rendered with its part number when
// part is not 0, spells one, goes out as the mark alone: the handler's
// quoting can spell a needle out of text that holds none, and its quotes and
// the attribute after them can complete one.
func (w *workerOutput) value(b []byte, hit []bool, part int) string {
	out := make([]byte, 0, len(b))
	for i, c := range b {
		switch {
		case !hit[i]:
			out = append(out, c)
		case i == 0 || !hit[i-1]:
			out = append(out, redacted...)
		}
	}
	if w.render == nil {
		return string(out)
	}
	w.view.Reset()
	if part == 0 {
		w.render.Log(w.ctx, slog.LevelInfo, "", "line", string(out))
	} else {
		w.render.Log(w.ctx, slog.LevelInfo, "", "line", string(out), "part", part)
	}
	shown := w.view.Bytes()
	for _, n := range w.needles {
		if bytes.Contains(out, n) || bytes.Contains(shown, n) {
			return redacted
		}
	}
	return string(out)
}

// attrsOnly drops a record's time, level and message, so render writes the
// attributes it is given as the text handler config.go installs writes them.
func attrsOnly(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && (a.Key == slog.TimeKey || a.Key == slog.LevelKey || a.Key == slog.MessageKey) {
		return slog.Attr{}
	}
	return a
}

// partEnd is where the part that starts b ends: at most outputPart bytes, and
// never inside a rune, unless b holds no rune start where one could be.
func partEnd(b []byte) int {
	if len(b) <= outputPart {
		return len(b)
	}
	for end := outputPart; end > outputPart-utf8.UTFMax; end-- {
		if utf8.RuneStart(b[end]) {
			return end
		}
	}
	return outputPart
}
