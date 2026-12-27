package main

import (
	"encoding/base64"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// TestCredentialForms: a credential's needles are each encoding a worker can
// print it in; a short credential's complete forms are needles, its
// fragments are not.
func TestCredentialForms(t *testing.T) {
	const s = `tok/en+va"lue@x:y? ~`
	forms := credential{user: "bot", secret: s}.forms()
	for name, want := range map[string]string{
		"raw":         s,
		"query":       url.QueryEscape(s),
		"path":        url.PathEscape(s),
		"userinfo":    strings.TrimPrefix(url.UserPassword("u", s).String(), "u:"),
		"json":        `tok/en+va\"lue@x:y? ~`,
		"base64":      base64.RawStdEncoding.EncodeToString([]byte(s)),
		"base64url":   base64.RawURLEncoding.EncodeToString([]byte(s)),
		"basic":       base64.RawStdEncoding.EncodeToString([]byte("bot:" + s)),
		"basicurlenc": base64.RawURLEncoding.EncodeToString([]byte("bot:" + s)),
	} {
		if !slices.Contains(forms, want) {
			t.Errorf("the %s form %q is no needle", name, want)
		}
	}
	short := credential{user: "u", secret: "abc"}.forms()
	for _, want := range []string{"abc", "YWJj", "dTphYmM"} {
		if !slices.Contains(short, want) {
			t.Errorf("a 3-byte credential lacks its complete form %q", want)
		}
	}
	if slices.Contains(short, "FiY") {
		t.Errorf("a 3-byte credential's needles = %q, want no base64 fragment under %d bytes", short, minNeedle)
	}
	if got := (credential{secret: "minted-token"}).forms(); !slices.Contains(got, base64.RawStdEncoding.EncodeToString([]byte("x-access-token:minted-token"))) {
		t.Error("a credential with no username lacks git's x-access-token Basic pair")
	}
}

// TestCredentialForms_Base64AtEveryAlignment: whatever bytes come before and
// after a credential in a blob, in either base64 alphabet, padded or not, one
// of its needles is in the encoded blob.
func TestCredentialForms_Base64AtEveryAlignment(t *testing.T) {
	// "~~~" and "???" encode to std base64's + and /, so each alphabet needs
	// its own needles.
	const s = "aligned~~~???credential"
	forms := credential{secret: s}.forms()
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		for before := range 6 {
			for after := range 4 {
				blob := enc.EncodeToString([]byte(strings.Repeat("\xfb", before) + s + strings.Repeat("\xff", after)))
				if !slices.ContainsFunc(forms, func(f string) bool { return strings.Contains(blob, f) }) {
					t.Errorf("no needle in %q (%d bytes before, %d after)", blob, before, after)
				}
			}
		}
	}
}

// TestCredentialForms_MultiLine: each line of a multi-line credential is a
// needle of its own, without its CR, and a line under minNeedle is not.
func TestCredentialForms_MultiLine(t *testing.T) {
	const key = "-----BEGIN TEST KEY-----\r\nAAAABBBBCCCCDDDD\r\nab\r\nEEEEFFFFGGGG\r\n-----END TEST KEY-----"
	forms := credential{secret: key}.forms()
	for _, line := range []string{"-----BEGIN TEST KEY-----", "AAAABBBBCCCCDDDD", "EEEEFFFFGGGG", "-----END TEST KEY-----"} {
		if !slices.Contains(forms, line) {
			t.Errorf("the line %q is no needle", line)
		}
	}
	if slices.Contains(forms, "ab") || slices.Contains(forms, "ab\r") {
		t.Error("a 2-byte line is a needle")
	}
}

// TestWorkerOutput_RedactsAMultiLineCredential: a multi-line credential the
// worker prints, in one Write or a byte at a time, leaves none of its lines
// in a record. Serial: swaps slog.Default.
func TestWorkerOutput_RedactsAMultiLineCredential(t *testing.T) {
	const key = "-----BEGIN TEST KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEF\nAASCBKcwggSjAgEAAoIBAQC7VJTU\n-----END TEST KEY-----"
	needles := needlesFor([]credential{{secret: key}})
	for name, chunks := range map[string][]string{"one write": {"key: " + key + "\n"}, "a byte at a time": eachByte("key: " + key + "\n")} {
		t.Run(name, func(t *testing.T) {
			lines, _, _ := needleRecords(t, needles, chunks...)
			if len(lines) != 4 || !strings.HasPrefix(lines[0], "key: ") {
				t.Fatalf("records = %q, want the key's 4 lines, the first keeping its text", lines)
			}
			for _, l := range lines {
				for part := range strings.SplitSeq(key, "\n") {
					if strings.Contains(l, part) {
						t.Errorf("record %q holds the key's line %q", l, part)
					}
				}
			}
		})
	}
}

// Token fixtures in GitHub's formats.
const (
	testPAT               = "ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8" // gitleaks:allow (made-up token)
	testInstallationToken = "ghs_value-not-shown.A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8.longer"
)

// testFineGrained is a fine-grained token: 22 characters, an underscore, 59
// or more.
var testFineGrained = "github_pat_" + strings.Repeat("A1", 11) + "_" + strings.Repeat("b2", 30)

// TestWorkerOutput_MasksWhatTheRunGets: the run's platform login (in token
// mode from its variables or else a plain-JSON RENOVATE_CONFIG, as Renovate
// reads it), and each credential classify finds by name or format in a
// variable the run gets (one RUN_KEEP_ENV lists in App mode, any in token
// mode), goes from what the worker prints, the text around it kept; an
// operator credential classify does not know is no needle, the bound drs
// leaves to Renovate's own masking. Serial: swaps slog.Default.
func TestWorkerOutput_MasksWhatTheRunGets(t *testing.T) {
	kept := []struct{ name, env, secret string }{
		{"the fork token by name", "RENOVATE_FORK_TOKEN=opaque-fork-token", "opaque-fork-token"},
		{"a token by format under another name", "INSTALLATION=" + testInstallationToken, testInstallationToken},
		{"a fine-grained token in a list", "RENOVATE_X_LIST=a," + testFineGrained + ",b", testFineGrained},
		{"a token a JSON string escapes", `RENOVATE_X={"a":"\u0067hp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"}`, testPAT},                           // gitleaks:allow (made-up token)
		{"an escaped token beside a number past float64", `RENOVATE_X={"n":1e400,"a":"\u0067hp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"}`, testPAT}, // gitleaks:allow (made-up token)
		{"a Redis URL", "RENOVATE_REDIS_URL=redis://u:redis-pass-x@r.invalid", "redis://u:redis-pass-x@r.invalid"},
		{"a token by format inside a Redis URL", "RENOVATE_REDIS_URL=redis://u:" + testPAT + "@r.invalid", testPAT},
		{"a token by format inside a token setting", "GITHUB_TOKEN=x-access-token:" + testInstallationToken, testInstallationToken},
	}
	for _, tc := range kept {
		name, _, _ := strings.Cut(tc.env, "=")
		for mode, l := range map[string]launch{
			"kept in App mode": workerStart(worker{uid: 200001}, "minted-token-value", []string{name}, []string{tc.env}, nil, nil),
			"token mode":       workerStart(worker{uid: 200001}, "", nil, []string{tc.env}, nil, nil),
		} {
			t.Run(tc.name+", "+mode, func(t *testing.T) {
				wantMasked(t, l.needles, tc.secret)
			})
		}
	}
	t.Run("the minted token", func(t *testing.T) {
		wantMasked(t, workerStart(worker{uid: 200001}, "minted-token-value", nil, nil, nil, nil).needles, "minted-token-value")
	})
	for source, own := range map[string][]string{
		"variables": {"RENOVATE_TOKEN=operator-token-value", "RENOVATE_USERNAME=bot", "RENOVATE_PASSWORD=platform-password"},
		"RENOVATE_CONFIG": {
			"RENOVATE_TOKEN=", "RENOVATE_USERNAME=",
			`RENOVATE_CONFIG={"token":"operator-token-value","username":"bot","password":"platform-password"}`,
		},
		"a variable beating RENOVATE_CONFIG": {
			"RENOVATE_TOKEN=operator-token-value", "RENOVATE_USERNAME=bot", "RENOVATE_PASSWORD=platform-password",
			`RENOVATE_CONFIG={"token":"config-token-value","username":"config-user","password":"config-password"}`,
		},
		"RENOVATE_CONFIG beside a number past float64": {
			`RENOVATE_CONFIG={"prHourlyLimit":1e400,"token":"operator-token-value","username":"bot","password":"platform-password"}`,
		},
		"a variable and RENOVATE_CONFIG": {
			"RENOVATE_USERNAME=bot", `RENOVATE_CONFIG={"token":"operator-token-value","username":"config-user","password":"platform-password"}`,
		},
	} {
		token := workerStart(worker{uid: 200001}, "", nil, own, nil, nil).needles
		for _, secret := range []string{"operator-token-value", "platform-password", base64.StdEncoding.EncodeToString([]byte("bot:platform-password"))} {
			t.Run("token mode's login from "+source+": "+secret, func(t *testing.T) { wantMasked(t, token, secret) })
		}
	}
	t.Run("token mode's login a variable overrides stays outside", func(t *testing.T) {
		own := []string{
			"RENOVATE_TOKEN=operator-token-value", "RENOVATE_USERNAME=bot", "RENOVATE_PASSWORD=platform-password",
			`RENOVATE_CONFIG={"token":"opaque-config-token-outside","password":"opaque-config-password-outside"}`,
		}
		l := workerStart(worker{uid: 200001}, "", nil, own, nil, nil)
		for _, s := range []string{"opaque-config-token-outside", "opaque-config-password-outside"} {
			wantWhole(t, l, s)
		}
	})
	t.Run("token mode's login as Renovate decodes a variable's backslash-n", func(t *testing.T) {
		own := []string{`RENOVATE_TOKEN=opaque-tok-one\nopaque-tok-two`, `RENOVATE_USERNAME=opaque-user\nx`, `RENOVATE_PASSWORD=opaque-pw-one\nopaque-pw-two`}
		needles := workerStart(worker{uid: 200001}, "", nil, own, nil, nil).needles
		for _, s := range []string{
			`opaque-tok-one\nopaque-tok-two`, `opaque-pw-one\nopaque-pw-two`,
			base64.RawStdEncoding.EncodeToString([]byte("opaque-tok-one\nopaque-tok-two")),
			base64.RawStdEncoding.EncodeToString([]byte("opaque-pw-one\nopaque-pw-two")),
			base64.RawStdEncoding.EncodeToString([]byte("opaque-user\nx:opaque-pw-one\nopaque-pw-two")),
		} {
			wantMasked(t, needles, s)
		}
	})
	t.Run("token mode's login keeps a plain-JSON value's backslash-n as written", func(t *testing.T) {
		own := []string{`RENOVATE_CONFIG={"password":"opaque-json-pw\\nopaque-second"}`}
		l := workerStart(worker{uid: 200001}, "", nil, own, nil, nil)
		wantMasked(t, l.needles, `opaque-json-pw\nopaque-second`)
		wantWhole(t, l, "opaque-second")
	})
	t.Run("token mode's prefixed installation token, bare", func(t *testing.T) {
		own := []string{"RENOVATE_TOKEN=x-access-token:" + testInstallationToken}
		wantMasked(t, workerStart(worker{uid: 200001}, "", nil, own, nil, nil).needles, testInstallationToken)
	})
	t.Run("the minted token beats a listed RENOVATE_CONFIG's", func(t *testing.T) {
		env := `RENOVATE_CONFIG={"token":"opaque-config-token-outside"}`
		wantWhole(t, workerStart(worker{uid: 200001}, "minted-token-value", []string{"RENOVATE_CONFIG"}, []string{env}, nil, nil), env)
	})
	for _, env := range []string{
		"RENOVATE_NPM_X_PASSWORD=npm-password-outside",
		`RENOVATE_HOST_RULES=[{"matchHost":"api.github.com","token":"opaque-github-rule-outside"}]`,
		`RENOVATE_CONFIG={token:'opaque-json5-token-outside'}`,
		`RENOVATE_CONFIG={"token":"opaque-trailing-token-outside"} {}`,
	} {
		name, _, _ := strings.Cut(env, "=")
		t.Run("the bound: "+name, func(t *testing.T) {
			wantWhole(t, workerStart(worker{uid: 200001}, "minted-token-value", []string{name}, []string{env}, nil, nil), env)
			wantWhole(t, workerStart(worker{uid: 200001}, "", nil, []string{env}, nil, nil), env)
		})
	}
}

// wantWhole fails t unless l's worker printing env records it whole: drs
// holds no needle for anything in it.
func wantWhole(t *testing.T, l launch, env string) {
	t.Helper()
	if lines, _, _ := needleRecords(t, l.needles, env+"\n"); len(lines) != 1 || lines[0] != env {
		t.Errorf("records = %q, want %q whole: drs holds no needle for it", lines, env)
	}
}

// wantMasked fails t unless the worker printing secret, between other text,
// records that text with secret marked.
func wantMasked(t *testing.T, needles []string, secret string) {
	t.Helper()
	lines, _, written := needleRecords(t, needles, "before "+secret+" after\n")
	if len(lines) != 1 || lines[0] != "before "+redacted+" after" {
		t.Errorf("records = %q, want %q", lines, "before "+redacted+" after")
	}
	if strings.Contains(strings.Join(written, "\n"), secret) {
		t.Errorf("a record holds %q", secret)
	}
}

// TestWorkerOutput_DropsAPartWhoseRecordSpellsANeedle: a needle that only
// the part attribute after the line's closing quote completes takes the part
// out. Serial: swaps slog.Default.
func TestWorkerOutput_DropsAPartWhoseRecordSpellsANeedle(t *testing.T) {
	const needle = `tail-of-it" part=1`
	line := "a b" + strings.Repeat("x", outputPart-len("a b")-len("tail-of-it")) + "tail-of-it" + strings.Repeat("y", outputPart) + "\n"
	lines, parts, written := needleRecords(t, []string{needle}, line)
	if len(lines) < 2 || parts[0] != "1" || lines[0] != redacted {
		t.Errorf("first part = %.40q (part %v), want %q", lines, parts, redacted)
	}
	for _, rec := range written {
		if strings.Contains(rec, needle) {
			t.Errorf("record %.80q spells the needle", rec)
		}
	}
}
