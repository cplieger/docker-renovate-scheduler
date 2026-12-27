package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"syscall"

	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/health/v2"
)

const (
	envAllowReadableKey = "ALLOW_READABLE_APP_KEY"
	// workerCannot is the can subcommand's exit code for a path closed to its
	// UID.
	workerCannot = 4
	// access(2)'s W_OK and X_OK: making an entry in a folder takes both.
	accessWrite, accessEnter = 2, 1

	keyFix = "on the host, give the key file to root (chown root:root) and close it to everybody else (chmod 0400), or give the secret mode 0400 where Docker Swarm or Kubernetes mounts it, then restart the container"
)

// errKeyReadable is drs's refusal of an App key the code of every repository
// could take.
var errKeyReadable = errors.New("the code a run starts can read the GitHub App's private key, which opens every repository of the installation")

// checkKeyReach refuses app's key file when a run could open it, or warns
// about it where ALLOW_READABLE_APP_KEY is true. w, the discovery run's
// worker, tries it, so whatever grants the access counts: a mode, an
// access-control list, or a folder above it. Each repository's own worker
// tries it again before its run (runRepository), for a grant to its number
// alone and one made since.
func checkKeyReach(ctx context.Context, app *appConfig, w worker, doors openDoors) error {
	if app == nil {
		return nil
	}
	readable, err := workerCan(ctx, w, "read", app.keyFile)
	switch {
	case err != nil:
		slog.Error("github app key not checked", "path", app.keyFile, "error", err,
			"hint", "drs opens the key file once as the user of a run, to see that no run can read it; give the container the capabilities compose.yaml lists")
		return err
	case !readable:
		return nil
	case envx.Bool(envx.K(envAllowReadableKey), false):
		slog.Warn("every run can read the github app key", "path", app.keyFile, "setting", envAllowReadableKey, "fix", keyFix)
		doors.add(health.DataReachWide().Name, idAppKey)
		app.keyShared = true
		return nil
	}
	slog.Error("github app key refused", "path", app.keyFile, "error", errKeyReadable,
		"hint", keyFix+"; "+envAllowReadableKey+"=true starts drs all the same, with a warning")
	return errKeyReadable
}

// workerCan reports whether w can do what ("read" a file, "write" into a
// folder) with path, asked of a child running as w. A child that gives neither
// answer is an error. Under drs's own UID, which loadUIDRange refuses and only
// a test's worker has, there is nothing to ask.
func workerCan(ctx context.Context, w worker, what, path string) (bool, error) {
	if int(w.uid) == os.Geteuid() {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, fsCallBudget)
	defer cancel()
	cmd, _, err := asWorker(ctx, w.uid, w.gid, "can", what, path)
	if err != nil {
		return false, err
	}
	err = cmd.Run()
	if err == nil {
		return true, nil
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == workerCannot {
		return false, nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return false, fmt.Errorf("try it as UID %d: %w", w.uid, err)
}

// canUse is the can subcommand, which drs runs as a worker UID: exit code 0
// when that UID can read the file or write into the folder args name,
// workerCannot when it is refused. It refuses UID 0, whose answer says nothing
// about a run.
func canUse(args []string) int {
	if len(args) != 2 || os.Geteuid() == 0 {
		slog.Error("can takes read or write and one path, and runs only as a repository UID")
		return workerRefused
	}
	watchStopLine()
	var err error
	switch args[0] {
	case "read":
		var f *os.File
		if f, err = os.Open(args[1]); err == nil { //nolint:gosec // drs passes the App key's own path
			_ = f.Close()
		}
	case "write":
		err = syscall.Access(args[1], accessWrite|accessEnter)
	default:
		return workerRefused
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, fs.ErrPermission):
		return workerCannot
	}
	slog.Error("cannot tell what this repository UID may do", "path", args[1], "error", err)
	return 1
}
