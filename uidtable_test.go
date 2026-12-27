package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// useAccounts points passwdPath and groupPath at files holding the image's
// renovate user, 12021, and nobody, 65534.
func useAccounts(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	oldPasswd, oldGroup := passwdPath, groupPath
	t.Cleanup(func() { passwdPath, groupPath = oldPasswd, oldGroup })
	passwdPath, groupPath = filepath.Join(dir, "passwd"), filepath.Join(dir, "group")
	for path, text := range map[string]string{
		passwdPath: "root:x:0:0:root:/root:/bin/bash\nrenovate:x:12021:12020::/home/renovate:/bin/bash\nnobody:x:65534:65534::/nonexistent:/usr/sbin/nologin\n",
		groupPath:  "root:x:0:\nrenovate:x:12022:\nnogroup:x:65534:\n",
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLoadUIDRange(t *testing.T) {
	useAccounts(t)
	for _, tc := range []struct {
		name, value string
		want        uidRange
		wantErr     string
	}{
		{name: "the default", want: uidRange{200000, 200999}},
		{name: "a range of two", value: "300000-300001", want: uidRange{300000, 300001}},
		{name: "no hyphen", value: "300000", wantErr: "two decimal UIDs"},
		{name: "a word", value: logCanary + "-300001", wantErr: "two decimal UIDs"},
		{name: "the highest UID", value: "2147483646-2147483647", want: uidRange{2147483646, 2147483647}},
		{name: "past the highest UID", value: "2147483647-2147483648", wantErr: "up to 2147483647"},
		{name: "UID 0", value: "0-100", wantErr: "UID 0"},
		{name: "one UID", value: "300000-300000", wantErr: "fewer than two"},
		{name: "reversed", value: "300001-300000", wantErr: "fewer than two"},
		{name: "a passwd UID", value: "12021-12023", wantErr: "holds 12021,"},
		{name: "a passwd GID", value: "12019-12020", wantErr: "holds 12020,"},
		{name: "a group GID", value: "12022-12030", wantErr: "holds 12022,"},
		{name: "nobody", value: "60000-70000", wantErr: "holds 65534,"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RUN_UID_RANGE", tc.value)
			got, err := loadUIDRange()
			if tc.wantErr == "" {
				if err != nil || got != tc.want {
					t.Errorf("loadUIDRange() = %v, %v, want %v", got, err, tc.want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("loadUIDRange() error = %v, want one naming %q", err, tc.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), logCanary) {
				t.Errorf("loadUIDRange() error %q repeats the raw setting", err)
			}
		})
	}
}

// TestUIDRange_RefusesDrsOwnIDs: a range holding drs's UID, its GID or one of
// its groups is refused, each named.
func TestUIDRange_RefusesDrsOwnIDs(t *testing.T) {
	useAccounts(t)
	own := drsIDs{uid: 300000, gid: 300100, groups: []int{300150, 300200}}
	for want, r := range map[string]uidRange{
		"drs's own UID":       {299999, 300000},
		"drs's own GID":       {300100, 300101},
		"one of drs's groups": {300199, 300200},
	} {
		if err := r.refuseHeldIDs(own); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("refuseHeldIDs(%d-%d) = %v, want a refusal naming %s", r.first, r.last, err, want)
		}
	}
	if err := (uidRange{300300, 300301}).refuseHeldIDs(own); err != nil {
		t.Errorf("refuseHeldIDs(a range holding none of them) = %v, want nil", err)
	}
}

// TestLoadUIDRange_RefusesDrsOwnIDs: loadUIDRange judges the range by drs's
// effective UID and GID and every group, end to end over the first of them
// that is not 0.
func TestLoadUIDRange_RefusesDrsOwnIDs(t *testing.T) {
	useAccounts(t)
	own, err := currentIDs()
	if err != nil {
		t.Fatal(err)
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	if own.uid != os.Geteuid() || own.gid != os.Getegid() || !slices.Equal(own.groups, groups) {
		t.Errorf("currentIDs() = %+v, want euid %d, egid %d, groups %v", own, os.Geteuid(), os.Getegid(), groups)
	}
	for _, id := range append([]int{own.uid, own.gid}, own.groups...) {
		if id <= 0 {
			continue
		}
		t.Setenv("RUN_UID_RANGE", fmt.Sprintf("%d-%d", id, id+1))
		if _, err := loadUIDRange(); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("holds %d, ", id)) {
			t.Errorf("loadUIDRange() over drs's own ID %d = %v, want a refusal naming it", id, err)
		}
		return
	}
	t.Skip("drs's euid, egid and groups are all 0 here")
}

func TestLoadUIDRange_RefusesUnreadableAccounts(t *testing.T) {
	useAccounts(t)
	passwdPath = filepath.Join(t.TempDir(), "missing")
	if _, err := loadUIDRange(); err == nil {
		t.Error("loadUIDRange() = nil with no passwd file, want an error: an unread file proves no range free")
	}
}

// keepState is a fresh hook that leaves every state alone.
func keepState(context.Context, uint32) error { return nil }

// testTable is a table at a path of t's own over 200000-200003: discovery
// takes 200000, so three repositories fit.
func testTable(t *testing.T) *uidTable {
	t.Helper()
	tbl, err := loadUIDTable(t.Context(), filepath.Join(t.TempDir(), uidTableName), uidRange{200000, 200003}, keepState)
	if err != nil {
		t.Fatal(err)
	}
	return tbl
}

func mustUID(t *testing.T, tbl *uidTable, id int64, name string) uint32 {
	t.Helper()
	uid, err := tbl.uidFor(t.Context(), id, name)
	if err != nil {
		t.Fatalf("uidFor(%d, %q) = %v", id, name, err)
	}
	return uid
}

// TestUIDTable_GivesEachIDOneUIDForGood pins the allocation: the first
// repository gets the UID after discovery's, an ID keeps its UID across a
// rename and a restart, a new ID under a known name gets a new UID, and no
// UID is given twice.
func TestUIDTable_GivesEachIDOneUIDForGood(t *testing.T) {
	tbl := testTable(t)
	if uid := mustUID(t, tbl, 11, "owner/a"); uid != 200001 {
		t.Errorf("first repository UID = %d, want 200001 (200000 is discovery's)", uid)
	}
	if uid := mustUID(t, tbl, 11, "owner/a"); uid != 200001 {
		t.Errorf("the same ID again = %d, want 200001", uid)
	}
	if uid := mustUID(t, tbl, 11, "owner/renamed"); uid != 200001 {
		t.Errorf("the same ID renamed = %d, want 200001", uid)
	}
	if uid := mustUID(t, tbl, 12, "owner/a"); uid != 200002 {
		t.Errorf("a new ID under the old name = %d, want a new UID 200002", uid)
	}

	again, err := loadUIDTable(t.Context(), tbl.path, tbl.rng, keepState)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if uid := mustUID(t, again, 11, "owner/renamed"); uid != 200001 {
		t.Errorf("ID 11 after a restart = %d, want 200001", uid)
	}
	if uid := mustUID(t, again, 13, "owner/c"); uid != 200003 {
		t.Errorf("the next new ID after a restart = %d, want 200003", uid)
	}
	if got := again.rows[0].Name; got != "owner/renamed" {
		t.Errorf("ID 11's name on disk = %q, want the rename", got)
	}
	if info, err := os.Stat(tbl.path); err != nil {
		t.Errorf("stat the table: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Errorf("table file mode = %v, want 0600", info.Mode().Perm())
	}
}

// TestUIDTable_KeysATokenModeRepositoryByItsName pins token mode's rows (ID
// 0): a name keeps its UID in any case, across a restart, and is found
// without one being given; another name, a rename included, gets a new UID;
// an App row with the same name is another repository; lookup gives no UID.
func TestUIDTable_KeysATokenModeRepositoryByItsName(t *testing.T) {
	tbl := testTable(t)
	if uid := mustUID(t, tbl, 0, "Group/Sub/Project"); uid != 200001 {
		t.Errorf("first token-mode repository = %d, want 200001", uid)
	}
	if uid := mustUID(t, tbl, 0, "group/sub/project"); uid != 200001 {
		t.Errorf("the same name in lower case = %d, want 200001", uid)
	}
	if uid := mustUID(t, tbl, 11, "group/sub/project"); uid != 200002 {
		t.Errorf("an App repository of that name = %d, want its own UID 200002", uid)
	}
	if uid, ok := tbl.lookup(0, "GROUP/SUB/PROJECT"); !ok || uid != 200001 {
		t.Errorf("lookup(the name) = %d, %v; want 200001", uid, ok)
	}
	if uid, ok := tbl.lookup(0, "group/sub/other"); ok || uid != 0 {
		t.Errorf("lookup(an unknown name) = %d, %v; want none", uid, ok)
	}
	if uid, ok := tbl.lookup(11, "anything"); !ok || uid != 200002 {
		t.Errorf("lookup(ID 11) = %d, %v; want 200002", uid, ok)
	}
	if len(tbl.rows) != 2 {
		t.Errorf("rows = %v, want lookup to give no UID", tbl.rows)
	}
	if got := tbl.absent(map[int64]bool{}); len(got) != 1 || got[0].ID != 11 {
		t.Errorf("absent(nothing listed) = %+v, want ID 11's row alone: an App pass never forgets a token-mode row", got)
	}
	again, err := loadUIDTable(t.Context(), tbl.path, tbl.rng, keepState)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if uid := mustUID(t, again, 0, "group/sub/project"); uid != 200001 {
		t.Errorf("the name after a restart = %d, want 200001", uid)
	}
	if uid := mustUID(t, again, 0, "group/sub/renamed"); uid != 200003 {
		t.Errorf("a renamed token-mode repository = %d, want a new UID 200003", uid)
	}
}

// TestUIDTable_RefusesANewIDOnceTheRangeIsTaken: the repositories that hold a
// UID keep it; a new one gets the named error.
func TestUIDTable_RefusesANewIDOnceTheRangeIsTaken(t *testing.T) {
	tbl := testTable(t)
	for id := int64(1); id <= 3; id++ {
		mustUID(t, tbl, id, "owner/r")
	}
	if _, err := tbl.uidFor(t.Context(), 4, "owner/new"); !errors.Is(err, errUIDRangeExhausted) {
		t.Errorf("uidFor(a fourth ID) = %v, want errUIDRangeExhausted", err)
	}
	if uid := mustUID(t, tbl, 2, "owner/r"); uid != 200002 {
		t.Errorf("ID 2 after the refusal = %d, want 200002", uid)
	}
}

// TestUIDTable_AFailedWriteGivesNoUID: a UID whose row did not reach the disk
// is not handed out, so the next repository gets it, and a rename that did
// not reach the disk keeps the old name.
func TestUIDTable_AFailedWriteGivesNoUID(t *testing.T) {
	tbl := testTable(t)
	good := tbl.path
	tbl.path = filepath.Join(t.TempDir(), "missing", uidTableName)
	if uid, err := tbl.uidFor(t.Context(), 7, "owner/r"); err == nil || uid != 0 {
		t.Fatalf("uidFor() = %d, %v with an unwritable table, want 0 and an error", uid, err)
	}
	tbl.path = good
	if uid := mustUID(t, tbl, 8, "owner/other"); uid != 200001 {
		t.Errorf("the next repository after the failed write = %d, want 200001", uid)
	}
	tbl.path = filepath.Join(t.TempDir(), "missing", uidTableName)
	if _, err := tbl.uidFor(t.Context(), 8, "owner/renamed"); err == nil {
		t.Fatal("uidFor(a rename) = nil with an unwritable table, want an error")
	}
	if got := tbl.rows[0].Name; got != "owner/other" {
		t.Errorf("name after the failed rename = %q, want the old name", got)
	}
}

// TestUIDTable_EmptiesTheStateBeforeTheRow: a new UID's state is emptied
// while no row on disk gives it out yet, and a failure there gives no UID, so
// the next repository gets that UID and its emptying again; a known ID's UID
// is not emptied.
func TestUIDTable_EmptiesTheStateBeforeTheRow(t *testing.T) {
	tbl := testTable(t)
	var emptied []uint32
	failing := false
	tbl.fresh = func(_ context.Context, uid uint32) error {
		emptied = append(emptied, uid)
		data, err := os.ReadFile(tbl.path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("read the table: %v", err)
		}
		if strings.Contains(string(data), strconv.FormatUint(uint64(uid), 10)) {
			t.Errorf("UID %d is on disk before its state was emptied: %s", uid, data)
		}
		if failing {
			return errors.New("the volume refused")
		}
		return nil
	}
	mustUID(t, tbl, 5, "owner/first")
	failing = true
	if uid, err := tbl.uidFor(t.Context(), 7, "owner/r"); err == nil || uid != 0 {
		t.Fatalf("uidFor() = %d, %v with a failing fresh, want 0 and an error", uid, err)
	}
	if len(tbl.rows) != 1 {
		t.Errorf("rows after the failed emptying = %v, want only ID 5's", tbl.rows)
	}
	failing = false
	if uid := mustUID(t, tbl, 8, "owner/other"); uid != 200002 {
		t.Errorf("the next repository = %d, want 200002", uid)
	}
	mustUID(t, tbl, 8, "owner/other")
	if want := []uint32{200001, 200002, 200002}; !slices.Equal(emptied, want) {
		t.Errorf("emptied = %v, want %v: each new ID's UID, the failed try's again, never a known ID's", emptied, want)
	}
}

// TestUIDTable_RefusesWhatItsLoaderWouldRefuse: uidFor never writes a table
// the next start refuses, so an ID that is no platform ID, a token-mode
// repository with no name, or a row that takes the table past its cap, gets
// no UID.
func TestUIDTable_RefusesWhatItsLoaderWouldRefuse(t *testing.T) {
	tbl := testTable(t)
	for _, tc := range []struct {
		id   int64
		name string
	}{{-1, "owner/r"}, {0, ""}} {
		if uid, err := tbl.uidFor(t.Context(), tc.id, tc.name); err == nil || uid != 0 {
			t.Errorf("uidFor(ID %d, %q) = %d, %v, want 0 and an error", tc.id, tc.name, uid, err)
		}
	}
	if uid, err := tbl.uidFor(t.Context(), 5, strings.Repeat("n", uidTableMax)); err == nil || uid != 0 {
		t.Errorf("uidFor(a row past the cap) = %d, %v, want 0 and an error", uid, err)
	}
	if len(tbl.rows) != 0 {
		t.Errorf("rows after the refusals = %v, want none", tbl.rows)
	}
	if uid := mustUID(t, tbl, 5, "owner/r"); uid != 200001 {
		t.Errorf("the first good ID after the refusals = %d, want 200001", uid)
	}
	if _, err := loadUIDTable(t.Context(), tbl.path, tbl.rng, keepState); err != nil {
		t.Errorf("reload after the refusals: %v", err)
	}
}

// TestLoadUIDTable_RefusesATableItCannotTrust: allocating past any of these
// could give one UID to two repositories.
func TestLoadUIDTable_RefusesATableItCannotTrust(t *testing.T) {
	for name, text := range map[string]string{
		"not JSON":        `{"rows":[`,
		"a UID outside":   `{"rows":[{"id":1,"uid":300000,"name":"a"}]}`,
		"discovery's UID": `{"rows":[{"id":1,"uid":200000,"name":"a"}]}`,
		"an ID twice":     `{"rows":[{"id":1,"uid":200001,"name":"a"},{"id":1,"uid":200002,"name":"b"}]}`,
		"a UID twice":     `{"rows":[{"id":1,"uid":200001,"name":"a"},{"id":2,"uid":200001,"name":"b"}]}`,
		"a name twice":    `{"rows":[{"id":0,"uid":200001,"name":"o/a"},{"id":0,"uid":200002,"name":"O/A"}]}`,
		"no ID, no name":  `{"rows":[{"uid":200001}]}`,
		"a negative ID":   `{"rows":[{"id":-1,"uid":200001,"name":"a"}]}`,
		"an empty file":   ``,
		"null":            `null`,
		"an empty object": `{}`,
		"null rows":       `{"rows":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), uidTableName)
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadUIDTable(t.Context(), path, uidRange{200000, 200003}, keepState); err == nil {
				t.Error("loadUIDTable() = nil, want a refusal")
			}
		})
	}
}
