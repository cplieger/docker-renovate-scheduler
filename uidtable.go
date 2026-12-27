package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/filesafe"
)

const (
	envRunUIDRange  = "RUN_UID_RANGE"
	defaultUIDRange = "200000-200999"
	uidTableName    = "uids.json"
	uidTableMax     = 8 << 20
	stateLockName   = "lock"
)

// errUIDRangeExhausted refuses a new repository once every UID of the range
// is taken; the repositories that hold one still run.
var errUIDRangeExhausted = errors.New("every UID of RUN_UID_RANGE is taken")

// passwdPath and groupPath are the image's account files; variables so a test
// can supply its own.
var passwdPath, groupPath = "/etc/passwd", "/etc/group"

// uidRange is RUN_UID_RANGE: the UIDs workers run under. Its first UID is the
// discovery run's, and each repository gets one of the rest.
type uidRange struct{ first, last uint32 }

// maxUIDBits bounds the UIDs drs hands out to 2147483647, which an int holds
// on every platform and which leaves out 4294967295, no valid UID.
const maxUIDBits = 31

// loadUIDRange reads RUN_UID_RANGE. It refuses a range holding 0 or a UID
// past maxUIDBits, drs's own UID, GID or groups, or any UID or GID the
// image's account files name, since a worker running with one would have
// that account's or group's access.
func loadUIDRange() (uidRange, error) {
	lo, hi, ok := strings.Cut(cmp.Or(envx.String(envx.K(envRunUIDRange)), defaultUIDRange), "-")
	first, errFirst := strconv.ParseUint(lo, 10, maxUIDBits)
	last, errLast := strconv.ParseUint(hi, 10, maxUIDBits)
	if !ok || errFirst != nil || errLast != nil {
		return uidRange{}, errors.New("RUN_UID_RANGE is not two decimal UIDs up to 2147483647 joined by a hyphen")
	}
	r := uidRange{first: uint32(first), last: uint32(last)}
	switch {
	case r.first == 0:
		return uidRange{}, errors.New("RUN_UID_RANGE holds UID 0")
	case r.last <= r.first:
		return uidRange{}, fmt.Errorf("RUN_UID_RANGE %d-%d holds fewer than two UIDs: one for discovery, one per repository", r.first, r.last)
	}
	own, err := currentIDs()
	if err != nil {
		return uidRange{}, err
	}
	if err := r.refuseHeldIDs(own); err != nil {
		return uidRange{}, err
	}
	return r, nil
}

// drsIDs is who drs runs as.
type drsIDs struct {
	groups   []int
	uid, gid int
}

func currentIDs() (drsIDs, error) {
	groups, err := os.Getgroups()
	if err != nil {
		return drsIDs{}, fmt.Errorf("read drs's own groups: %w", err)
	}
	return drsIDs{uid: os.Geteuid(), gid: os.Getegid(), groups: groups}, nil
}

func (r uidRange) holds(id int64) bool {
	return id >= int64(r.first) && id <= int64(r.last)
}

// refuseHeldIDs refuses r when it holds one of own's IDs, or any UID or GID
// the image's account files name.
func (r uidRange) refuseHeldIDs(own drsIDs) error {
	for _, held := range []struct {
		what string
		ids  []int
	}{{"drs's own UID", []int{own.uid}}, {"drs's own GID", []int{own.gid}}, {"one of drs's groups", own.groups}} {
		for _, id := range held.ids {
			if r.holds(int64(id)) {
				return fmt.Errorf("RUN_UID_RANGE %d-%d holds %d, %s", r.first, r.last, id, held.what)
			}
		}
	}
	for _, f := range []struct {
		path   string
		fields []int
	}{{passwdPath, []int{2, 3}}, {groupPath, []int{2}}} {
		ids, err := accountIDs(f.path, f.fields)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if r.holds(int64(id)) {
				return fmt.Errorf("RUN_UID_RANGE %d-%d holds %d, which %s names", r.first, r.last, id, f.path)
			}
		}
	}
	return nil
}

// accountIDs returns the numeric fields of every entry of an account file.
func accountIDs(path string, fields []int) ([]uint32, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- the image's own account file
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var ids []uint32
	for line := range strings.Lines(string(data)) {
		parts := strings.Split(strings.TrimSpace(line), ":")
		for _, f := range fields {
			if f >= len(parts) {
				continue
			}
			if id, err := strconv.ParseUint(parts[f], 10, 32); err == nil {
				ids = append(ids, uint32(id))
			}
		}
	}
	return ids, nil
}

// uidRow is one repository's UID. In App mode the GitHub repository ID keys
// it, which survives a rename, and the name is kept for the logs; in token
// mode, where drs reads no platform, its ID is 0 and the name keys it in any
// case, so a renamed repository gets a new UID.
type uidRow struct {
	Name string `json:"name"`
	ID   int64  `json:"id"`
	UID  uint32 `json:"uid"`
}

type uidFile struct {
	Rows []uidRow `json:"rows"`
}

// uidTable maps repositories to UIDs. A UID goes to one repository only,
// ever, so no repository's run can reach the state another left behind. rows is read
// and written only by functions fsGate.do runs, whose slot orders them, a
// call that outlived its deadline included.
type uidTable struct {
	// fresh empties a new UID's state before its row is written.
	fresh func(ctx context.Context, uid uint32) error
	path  string
	rows  []uidRow
	rng   uidRange
}

func uidTablePath() string { return filepath.Join(stateRoot, uidTableName) }

// loadUIDTable reads the table at path; no file is an empty table. It refuses
// a table it cannot read whole, a document with no rows list, a row outside
// rng's repository UIDs and a repository or UID held twice: allocating past
// such a table could give one UID to two repositories. fresh empties the state of
// each new UID before the table gives it out.
func loadUIDTable(ctx context.Context, path string, rng uidRange, fresh func(ctx context.Context, uid uint32) error) (*uidTable, error) {
	t := &uidTable{path: path, rng: rng, fresh: fresh}
	data, err := filesafe.ReadBounded(ctx, path, uidTableMax)
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the UID table: %w", err)
	}
	// A pointer, so a document that lost its rows (null, {}) is told apart
	// from a table with none.
	var file struct {
		Rows *[]uidRow `json:"rows"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse the UID table: %w", err)
	}
	if file.Rows == nil {
		return nil, errors.New("the UID table holds no rows list")
	}
	keys, uids := make(map[uidRow]bool), make(map[uint32]bool)
	for _, r := range *file.Rows {
		switch {
		case r.ID < 0, r.ID == 0 && r.Name == "":
			return nil, fmt.Errorf("the UID table holds repository ID %d named %q", r.ID, r.Name)
		case r.UID <= rng.first || r.UID > rng.last:
			return nil, fmt.Errorf("the UID table gives UID %d, outside RUN_UID_RANGE's repository UIDs %d-%d", r.UID, rng.first+1, rng.last)
		case keys[r.key()] || uids[r.UID]:
			return nil, fmt.Errorf("the UID table holds repository %d %q or UID %d twice", r.ID, r.Name, r.UID)
		}
		keys[r.key()], uids[r.UID] = true, true
	}
	t.rows = *file.Rows
	return t, nil
}

// key is what identifies r's repository: its ID, or a token-mode row's name
// in lower case.
func (r uidRow) key() uidRow {
	if r.ID != 0 {
		return uidRow{ID: r.ID}
	}
	return uidRow{Name: strings.ToLower(r.Name)}
}

// lookup is the UID of the repository id names, or with id 0 name, without
// giving one.
func (t *uidTable) lookup(id int64, name string) (uint32, bool) {
	want := uidRow{ID: id, Name: name}.key()
	for _, r := range t.rows {
		if r.key() == want {
			return r.UID, true
		}
	}
	return 0, false
}

// uidFor returns the UID of the repository id names, or in token mode, with
// id 0, name, giving it the next one past every UID given so far on its first
// sight, and records name as its. A new UID's state is emptied
// before its row is written, so a crash between the two hands the same UID
// out, and empties it, again; and the table is on disk, durably, before
// uidFor returns a new UID, so a crash cannot hand it out again.
func (t *uidTable) uidFor(ctx context.Context, id int64, name string) (uint32, error) {
	want := uidRow{ID: id, Name: name}.key()
	if id < 0 || want == (uidRow{}) {
		return 0, fmt.Errorf("repository ID %d named %q names no repository", id, name)
	}
	next := t.rng.first + 1
	for i, r := range t.rows {
		if r.key() != want {
			next = max(next, r.UID+1)
			continue
		}
		if r.Name != name {
			t.rows[i].Name = name
			if err := t.save(ctx); err != nil {
				t.rows[i].Name = r.Name
				return 0, err
			}
		}
		return r.UID, nil
	}
	if next > t.rng.last {
		return 0, errUIDRangeExhausted
	}
	if err := t.fresh(ctx, next); err != nil {
		return 0, err
	}
	t.rows = append(t.rows, uidRow{ID: id, UID: next, Name: name})
	if err := t.save(ctx); err != nil {
		t.rows = t.rows[:len(t.rows)-1]
		return 0, err
	}
	return next, nil
}

// absent are the App-mode rows whose repository ID listed does not hold.
func (t *uidTable) absent(listed map[int64]bool) []uidRow {
	var rows []uidRow
	for _, r := range t.rows {
		if r.ID != 0 && !listed[r.ID] {
			rows = append(rows, r)
		}
	}
	return rows
}

func (t *uidTable) save(ctx context.Context) error {
	data, err := json.Marshal(uidFile{Rows: t.rows})
	if err != nil {
		return fmt.Errorf("encode the UID table: %w", err)
	}
	if len(data) > uidTableMax {
		return fmt.Errorf("write the UID table: it would pass the %d-byte cap its next load reads", uidTableMax)
	}
	res, err := filesafe.WriteFile(ctx, t.path, data, filesafe.WithMode(0o600))
	if err != nil {
		return fmt.Errorf("write the UID table: %w", err)
	}
	if !res.Durable {
		return errors.New("write the UID table: the new table may not survive a crash")
	}
	return nil
}
