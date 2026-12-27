package main

import (
	"slices"
	"strings"
	"testing"
)

// TestReadDiscovered: the discovery run's list gives each entry's name and
// the entry as compact JSON, an object's settings kept; anything else is
// refused.
func TestReadDiscovered(t *testing.T) {
	got, err := readDiscovered([]byte(" [\"a/b\", {\"repository\": \"c/d\", \"labels\": [\"x\"]}]\n"))
	want := []repoEntry{{name: "a/b", entry: []byte(`"a/b"`)}, {name: "c/d", entry: []byte(`{"repository":"c/d","labels":["x"]}`)}}
	if err != nil || !slices.EqualFunc(got, want, func(a, b repoEntry) bool { return a.name == b.name && string(a.entry) == string(b.entry) }) {
		t.Errorf("readDiscovered() = %+v, %v; want %+v", got, err, want)
	}
	if got, err := readDiscovered([]byte("[]")); err != nil || len(got) != 0 {
		t.Errorf("readDiscovered([]) = %+v, %v; want no entry and no error", got, err)
	}
	if got, err := readDiscovered([]byte(`[{"repository":"a/x","Repository":"b/y"}]`)); err != nil || len(got) != 1 || got[0].name != "a/x" {
		t.Errorf("readDiscovered() of a case collision = %+v, %v; want a/x, the key Renovate reads", got, err)
	}
	for data, want := range map[string]string{`["a/b"`: "not valid JSON", "{}": "not a JSON array"} {
		if _, err := readDiscovered([]byte(data)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("readDiscovered(%q) = %v, want an error saying it is %s", data, err, want)
		}
	}
	for _, bad := range []string{"", "null", "{}", `"a/b"`, "[1]", "[null]", `[""]`, `[{"repository":""}]`, `[{"repository":5}]`, `[{"REPOSITORY":"a/b"}]`, `[{"labels":[]}]`, `["a/b"`} {
		if got, err := readDiscovered([]byte(bad)); err == nil {
			t.Errorf("readDiscovered(%q) = %+v, want an error", bad, got)
		}
	}
}
