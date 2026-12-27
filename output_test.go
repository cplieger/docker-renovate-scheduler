package main

import (
	"encoding/base64"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cplieger/go/apptest/alertrules"
)

// outputRecords writes chunks to a workerOutput holding every wire form of
// secrets, flushes it, and returns its records' line and part fields.
func outputRecords(t *testing.T, secrets []string, chunks ...string) (lines, parts []string) {
	t.Helper()
	var needles []string
	for _, s := range secrets {
		needles = append(needles, credential{secret: s}.forms()...)
	}
	lines, parts, _ = needleRecords(t, needles, chunks...)
	return lines, parts
}

// needleRecords is outputRecords over needles as given; written holds each
// record as the handler wrote it.
func needleRecords(t *testing.T, needles []string, chunks ...string) (lines, parts, written []string) {
	t.Helper()
	read := logLines(t)
	w := newWorkerOutput(t.Context(), needles...)
	for _, c := range chunks {
		if n, err := w.Write([]byte(c)); n != len(c) || err != nil {
			t.Fatalf("Write(%d bytes) = %d, %v", len(c), n, err)
		}
	}
	w.flush()
	written = read()
	for _, line := range written {
		rec := parseLogfmt(t, line)
		if rec["msg"] != outputMsg {
			t.Fatalf("a record other than %q: %s", outputMsg, line)
		}
		lines, parts = append(lines, rec["line"]), append(parts, rec["part"])
	}
	return lines, parts, written
}

// eachByte is s as one chunk per byte, so a rune arrives in pieces.
func eachByte(s string) []string {
	chunks := make([]string, len(s))
	for i := range len(s) {
		chunks[i] = s[i : i+1]
	}
	return chunks
}

// TestWorkerOutput_RecordsEachLineAsData: each line, also one written in
// pieces or left unfinished, is one record whose line value is the line.
// Serial: swaps slog.Default.
func TestWorkerOutput_RecordsEachLineAsData(t *testing.T) {
	lines, parts := outputRecords(t, nil, `msg="run fin`, "ished\" ok=1\n\nlast, unfinished")
	want := []string{`msg="run finished" ok=1`, "", "last, unfinished"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Errorf("lines = %q, want %q", lines, want)
	}
	for i, p := range parts {
		if p != "" {
			t.Errorf("record %d carries part=%s, want no part for a line that fits", i, p)
		}
	}
}

// TestWorkerOutput_RecordsAPartAtTheThreshold: a part goes out as soon as the
// line holds outputPart plus the hold, and not a byte before, ahead of any
// flush. Serial: swaps slog.Default.
func TestWorkerOutput_RecordsAPartAtTheThreshold(t *testing.T) {
	read := logLines(t)
	w := newWorkerOutput(t.Context())
	if _, err := w.Write([]byte(strings.Repeat("a", outputPart+utf8.UTFMax-1))); err != nil {
		t.Fatal(err)
	}
	if got := read(); len(got) != 1 || got[0] != "" {
		t.Errorf("records a byte short of the threshold = %q, want none", got)
	}
	if _, err := w.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if got := read(); len(got) != 1 || parseLogfmt(t, got[0])["part"] != "1" {
		t.Errorf("records at the threshold = %d %q, want part 1 alone", len(got), got)
	}
	w.flush()
}

// TestWorkerOutput_SplitsALongLine: a line longer than outputPart goes out in
// numbered parts that join back to it; the line after it is whole again.
// Serial: swaps slog.Default.
func TestWorkerOutput_SplitsALongLine(t *testing.T) {
	long := strings.Repeat("a", 2*outputPart) + "tail"
	lines, parts := outputRecords(t, nil, long[:outputPart/2], long[outputPart/2:]+"\nnext\n")
	if got, want := strings.Join(parts, ","), "1,2,3,"; got != want {
		t.Errorf("parts = %s, want %s", got, want)
	}
	if got := strings.Join(lines[:len(lines)-1], ""); got != long {
		t.Errorf("the parts join to %d bytes, want the %d-byte line", len(got), len(long))
	}
	if last := lines[len(lines)-1]; last != "next" {
		t.Errorf("the line after the long one = %q, want %q", last, "next")
	}
}

// TestWorkerOutput_RedactsAcrossACut: a secret that straddles a part
// boundary is replaced on each side of it, in a finished line and in one
// still being written, so no part holds a piece of it. Serial: swaps
// slog.Default.
func TestWorkerOutput_RedactsAcrossACut(t *testing.T) {
	const secret = "s3cr3t-token-value"
	line := strings.Repeat("x", outputPart-5) + secret + strings.Repeat("y", outputPart)
	want := strings.Repeat("x", outputPart-5) + redacted + redacted + strings.Repeat("y", outputPart)
	for name, chunks := range map[string][]string{
		"finished line":            {line + "\n"},
		"written a byte at a time": strings.Split(line, ""),
	} {
		t.Run(name, func(t *testing.T) {
			lines, _ := outputRecords(t, []string{secret}, chunks...)
			if got := strings.Join(lines, ""); got != want {
				t.Errorf("the parts join to %d bytes, want the %d-byte redacted line", len(got), len(want))
			}
			for i, l := range lines {
				if strings.Contains(l, secret[:6]) || strings.Contains(l, secret[len(secret)-6:]) {
					t.Errorf("part %d holds a piece of the secret", i+1)
				}
			}
		})
	}
}

// TestWorkerOutput_RedactsEveryWireForm: a secret printed raw, base64-encoded,
// as git's basic credential, percent-encoded or JSON-escaped is replaced in
// each form. Serial: swaps slog.Default.
func TestWorkerOutput_RedactsEveryWireForm(t *testing.T) {
	const secret = `ghs_s3cr"t/v+l&u e`
	forms := map[string]string{
		"raw":    secret,
		"base64": base64.StdEncoding.EncodeToString([]byte(secret)),
		"basic":  "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+secret)),
		"query":  "https://example.invalid/?t=" + url.QueryEscape(secret),
		"path":   "https://x-access-token:" + url.PathEscape(secret) + "@example.invalid/o/r.git",
		"json":   `{"token":` + strconv.Quote(secret) + `}`,
	}
	for name, text := range forms {
		t.Run(name, func(t *testing.T) {
			lines, _ := outputRecords(t, []string{secret}, "before "+text+" after\n")
			if len(lines) != 1 || !strings.Contains(lines[0], redacted) {
				t.Fatalf("lines = %q, want one with %s", lines, redacted)
			}
			for _, form := range (credential{secret: secret}).forms() {
				if strings.Contains(lines[0], form) {
					t.Errorf("line %q still holds the %d-byte form %q", lines[0], len(form), form)
				}
			}
			if !strings.HasPrefix(lines[0], "before ") || !strings.HasSuffix(lines[0], " after") {
				t.Errorf("line %q lost the text around the secret", lines[0])
			}
		})
	}
}

// TestWorkerOutput_RedactsOverlappingSecrets: where two secrets overlap in a
// line, the run they cover together becomes one mark and no piece of either
// survives. Serial: swaps slog.Default.
func TestWorkerOutput_RedactsOverlappingSecrets(t *testing.T) {
	lines, _ := outputRecords(t, []string{"abcdefgh", "efghijkl"}, "x abcdefghijkl y\n")
	if want := "x " + redacted + " y"; len(lines) != 1 || lines[0] != want {
		t.Errorf("lines = %q, want [%q]", lines, want)
	}
}

// TestWorkerOutput_RedactsAJSONFormEndingInAQuote: the JSON form of a secret
// that ends in a quote keeps that escaped quote, so the printed JSON value is
// replaced whole. Serial: swaps slog.Default.
func TestWorkerOutput_RedactsAJSONFormEndingInAQuote(t *testing.T) {
	lines, _ := outputRecords(t, []string{`tok3n-value"`}, `{"t":"tok3n-value\""}`+"\n")
	if want := `{"t":"` + redacted + `"}`; len(lines) != 1 || lines[0] != want {
		t.Errorf("lines = %q, want [%q]", lines, want)
	}
}

// TestWorkerOutput_DropsAValueItsRenderingSpellsANeedleIn: a value that holds
// no needle but whose record would spell one goes out as the mark alone: the
// handler's quoting turns a tab back into a credential's backslash and t, its
// closing quote completes a needle that ends in one, and a mark can complete
// one with the text after it. Serial: swaps slog.Default.
func TestWorkerOutput_DropsAValueItsRenderingSpellsANeedleIn(t *testing.T) {
	for name, tc := range map[string]struct {
		needles []string
		text    string
	}{
		"quoting":       {credential{secret: `p\tw0rd-v4lue`}.forms(), "x p\tw0rd-v4lue y"},
		"closing quote": {[]string{`tok3n-v4lue"`}, "x tok3n-v4lue"},
		"mark":          {[]string{"s3cr3t-value", "ted]x-tail"}, "s3cr3t-valuex-tail"},
	} {
		t.Run(name, func(t *testing.T) {
			lines, _, written := needleRecords(t, tc.needles, tc.text+"\n")
			if len(lines) != 1 || lines[0] != redacted {
				t.Errorf("lines = %q, want [%q]", lines, redacted)
			}
			for _, rec := range written {
				for _, n := range tc.needles {
					if strings.Contains(rec, n) {
						t.Errorf("record %q spells %q", rec, n)
					}
				}
			}
		})
	}
	lines, _, _ := needleRecords(t, []string{"s3cr3t-value"}, "x y\n")
	if want := []string{"x y"}; strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Errorf("a value no rendering spells a needle in = %q, want %q", lines, want)
	}
}

// TestWorkerOutput_MarksOccurrencesStillArrivingAtACut: when a part is cut,
// an occurrence whole in the bytes kept back, overlapped by one still
// arriving, leaves the bytes as printed for the later one to match, so no
// part holds a piece of either: two needles, and one needle overlapping
// itself. Serial: swaps slog.Default.
func TestWorkerOutput_MarksOccurrencesStillArrivingAtACut(t *testing.T) {
	for name, tc := range map[string]struct {
		needles      []string
		text, pieces string
	}{
		"two needles": {[]string{"abcdefgh", "efghijkl"}, "abcdefghijkl", "abcd efgh ijkl"},
		"one needle":  {[]string{"abcabcab"}, "abcabcabcab", "abca bcab cab"},
	} {
		t.Run(name, func(t *testing.T) {
			// The first cut comes when the line holds outputPart plus the hold,
			// 11 bytes: the first occurrence ends right there.
			line := strings.Repeat("x", outputPart+3) + tc.text + strings.Repeat("y", outputPart)
			lines, _, _ := needleRecords(t, tc.needles, eachByte(line+"\n")...)
			want := strings.Repeat("x", outputPart+3) + redacted + strings.Repeat("y", outputPart)
			if got := strings.Join(lines, ""); got != want {
				t.Errorf("the parts join to %d bytes ending %q, want %d bytes", len(got), tail(got), len(want))
			}
			for i, l := range lines {
				for piece := range strings.FieldsSeq(tc.pieces) {
					if strings.Contains(l, piece) {
						t.Errorf("part %d holds %q", i+1, piece)
					}
				}
			}
		})
	}
}

// TestWorkerOutput_MarksANeedlePrefixAtFlush: a worker stopped part way
// through a secret leaves a piece no occurrence covers, so the unfinished last
// line ends in the mark where that piece was, also after parts already went
// out. Serial: swaps slog.Default.
func TestWorkerOutput_MarksANeedlePrefixAtFlush(t *testing.T) {
	const secret = "ghs_0123456789abcdef" // gitleaks:allow (made-up token)
	long := strings.Repeat("a", outputPart+30)
	for name, tc := range map[string]struct{ text, want string }{
		"one record":  {"token=" + secret[:9], "token=" + redacted},
		"after parts": {long + secret[:9], long + redacted},
	} {
		t.Run(name, func(t *testing.T) {
			lines, _, _ := needleRecords(t, []string{secret}, tc.text)
			if got := strings.Join(lines, ""); got != tc.want {
				t.Errorf("the flushed line ends %q, want it to end %q", tail(got), tail(tc.want))
			}
		})
	}
}

// tail is the end of s, short enough to print.
func tail(s string) string {
	return s[max(0, len(s)-16):]
}

// TestWorkerOutput_CutsAtARuneStart: a part never ends inside a rune, so each
// part is valid UTF-8 and the parts still join to the line, also when a write
// with no needle to hold for ends inside one exactly at outputPart. Serial:
// swaps slog.Default.
func TestWorkerOutput_CutsAtARuneStart(t *testing.T) {
	long := strings.Repeat("a", outputPart-1) + strings.Repeat("é", outputPart)
	for name, chunks := range map[string][]string{
		"finished line":  {long + "\n"},
		"written in two": {long[:outputPart+3], long[outputPart+3:] + "\n"},
		"cut mid-rune":   {long[:outputPart], long[outputPart:] + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			lines, _ := outputRecords(t, nil, chunks...)
			if got := strings.Join(lines, ""); got != long {
				t.Fatalf("the parts join to %d bytes, want the %d-byte line", len(got), len(long))
			}
			if first := len(lines[0]); first != outputPart-1 {
				t.Errorf("first part = %d bytes, want %d: the cut must not split the rune at the boundary", first, outputPart-1)
			}
			for i, l := range lines {
				if !utf8.ValidString(l) {
					t.Errorf("part %d is not valid UTF-8", i+1)
				}
			}
		})
	}
}

// TestWorkerOutput_RecordsAtTheLowestLevel: with the logger at warn, worker
// lines are recorded at WARN, not dropped. Serial: swaps slog.Default.
func TestWorkerOutput_RecordsAtTheLowestLevel(t *testing.T) {
	for _, tc := range []struct {
		level slog.Level
		want  string
	}{{slog.LevelDebug, "DEBUG"}, {slog.LevelWarn, "WARN"}, {slog.LevelError, "ERROR"}} {
		t.Run(tc.want, func(t *testing.T) {
			read := logLinesAt(t, tc.level)
			w := newWorkerOutput(t.Context())
			_, _ = w.Write([]byte("WARN: a Renovate line\n"))
			lines := read()
			if len(lines) != 1 || parseLogfmt(t, lines[0])["level"] != tc.want {
				t.Errorf("records = %q, want one at %s", lines, tc.want)
			}
		})
	}
}

// TestLogQLRulesIgnoreWorkerOutput runs each rule of alerts/logql.yaml over
// both sides: every genuine line the daemon writes, of which the rule keeps
// at least one, and each of them printed by the worker, of which it keeps
// none. Serial: swaps slog.Default.
func TestLogQLRulesIgnoreWorkerOutput(t *testing.T) {
	genuine := logqlLines(t)
	read := logLines(t)
	w := newWorkerOutput(t.Context())
	for _, line := range genuine {
		_, _ = w.Write([]byte(line + "\n"))
	}
	wrapped := read()
	if len(wrapped) != len(genuine) {
		t.Fatalf("%d worker records for %d lines", len(wrapped), len(genuine))
	}
	for _, r := range alertrules.Load(t, logqlRules) {
		t.Run(r.Alert, func(t *testing.T) {
			kept := 0
			for _, line := range genuine {
				if alertrules.Matches(t, logqlRules, r.Alert, line) {
					kept++
				}
			}
			if kept == 0 {
				t.Error("keeps no genuine line, so the imitation side proves nothing")
			}
			for i, line := range wrapped {
				if alertrules.Matches(t, logqlRules, r.Alert, line) {
					t.Errorf("keeps the worker's copy of line %d: %s", i, line)
				}
			}
		})
	}
}
