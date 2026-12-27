package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"

	"github.com/cplieger/go/filesafe"
)

const (
	containedName = "contained.json"
	containedMax  = 1 << 20
)

// errContainedUnreadable is a contained record whose content drs cannot
// read as one, as opposed to a read that failed.
var errContainedUnreadable = errors.New("the contained record is not a list of repository UIDs")

// containedPath is the record of the repositories whose run was contained, by
// their UID (uidTable), oldest containment first: a pass runs them after the
// others, in that order, until one runs complete, so a repository that halts
// drs cannot stop the rest from running, nor one that keeps halting it a
// repaired one.
func containedPath() string { return filepath.Join(stateRoot, containedName) }

// readContained is the contained record at path; no file is an empty one.
func readContained(ctx context.Context, path string) ([]uint32, error) {
	data, err := filesafe.ReadBounded(ctx, path, containedMax)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the contained record: %w", err)
	}
	var file struct {
		UIDs *[]uint32 `json:"uids"`
	}
	if err := json.Unmarshal(data, &file); err != nil || file.UIDs == nil || slices.Contains(*file.UIDs, 0) {
		return nil, errContainedUnreadable
	}
	return *file.UIDs, nil
}

// markContained moves uid to the end of the contained record at path, or with
// contained false takes it out, reading and writing the record in one call
// (fsGate.do runs it), durably through a temporary file. A record drs cannot
// read as one is replaced, with a warning: it only orders runs. A read that
// failed keeps it.
func markContained(ctx context.Context, path string, uid uint32, contained bool) error {
	uids, err := readContained(ctx, path)
	switch {
	case errors.Is(err, errContainedUnreadable):
		slog.Warn("replacing the contained record drs cannot read", "path", path)
	case err != nil:
		return err
	}
	uids = slices.DeleteFunc(uids, func(r uint32) bool { return r == uid })
	if contained {
		uids = append(uids, uid)
	}
	data, err := json.Marshal(struct {
		UIDs []uint32 `json:"uids"`
	}{UIDs: append([]uint32{}, uids...)})
	if err != nil {
		return fmt.Errorf("encode the contained record: %w", err)
	}
	res, err := filesafe.WriteFile(ctx, path, data, filesafe.WithMode(0o600))
	if err != nil {
		return fmt.Errorf("write the contained record: %w", err)
	}
	if !res.Durable {
		return errors.New("write the contained record: it may not survive a crash")
	}
	return nil
}
