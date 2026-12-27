package main

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/url"
	"slices"
	"strings"
)

// minNeedle is the shortest fragment of a credential workerOutput looks
// for: a piece of its base64 inside a larger blob, or one line of a
// multi-line credential. A fragment any shorter carries too little of the
// credential to matter and would redact ordinary text. A complete form of a
// credential is a needle whatever its length.
const minNeedle = 8

// jsonShaped reports whether value starts as a JSON object or array does.
func jsonShaped(value string) bool {
	trimmed := strings.TrimSpace(value)
	return strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")
}

// plainJSON is value decoded when it is one plain-JSON object or array,
// each number kept as written, so a number past float64's range (1e400),
// which JSON5 reads as Infinity, does not lose the whole document.
func plainJSON(value string) (any, bool) {
	if !jsonShaped(value) {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(value))
	dec.UseNumber()
	var doc any
	if dec.Decode(&doc) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, false
	}
	return doc, true
}

// needlesFor is every form a worker can print each of creds in.
func needlesFor(creds []credential) []string {
	var needles []string
	for _, c := range creds {
		if c.secret != "" {
			needles = append(needles, c.forms()...)
		}
	}
	slices.Sort(needles)
	return slices.Compact(needles)
}

// credential is a secret and the username a Basic header pairs it with, if
// any.
type credential struct{ user, secret string }

// forms is every spelling a worker can print c's secret in. Complete forms
// are needles at any length: raw; query, path and userinfo escapes; JSON
// escape; base64 in both alphabets, unpadded, of the secret and of its whole
// Basic pair (git's x-access-token when c has no user). Fragments are needles
// from minNeedle bytes: its base64 inside a larger blob at the three byte
// alignments, and each line of a multi-line secret with that line's forms.
func (c credential) forms() []string {
	s := c.secret
	var j bytes.Buffer
	enc := json.NewEncoder(&j)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // a string always encodes, as "..." and a newline
	pair := cmp.Or(c.user, "x-access-token") + ":" + s
	forms := []string{
		s, url.QueryEscape(s), url.PathEscape(s),
		strings.TrimPrefix(url.UserPassword("u", s).String(), "u:"),
		string(j.Bytes()[1 : j.Len()-2]),
	}
	var fragments []string
	for _, b64 := range [...]*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
		forms = append(forms, b64.EncodeToString([]byte(s)), b64.EncodeToString([]byte(pair)))
		for k := range 3 {
			// The characters only s's own bits decide, after k leading bytes.
			e := b64.EncodeToString(append(make([]byte, k, k+len(s)), s...))
			if from, to := (8*k+5)/6, 8*(k+len(s))/6; to > from {
				fragments = append(fragments, e[from:to])
			}
		}
	}
	if strings.Contains(s, "\n") {
		for line := range strings.SplitSeq(s, "\n") {
			if line = strings.TrimSuffix(line, "\r"); len(line) >= minNeedle {
				fragments = append(fragments, credential{secret: line}.forms()...)
			}
		}
	}
	for _, f := range fragments {
		if len(f) >= minNeedle {
			forms = append(forms, f)
		}
	}
	return forms
}
