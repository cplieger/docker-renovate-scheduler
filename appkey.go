package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"

	"github.com/cplieger/go/envx/v3"
)

const (
	envAllowReadableKey = "ALLOW_READABLE_APP_KEY"
	// keyClosed is the can-read subcommand's exit code for a file its UID
	// cannot open.
	keyClosed = 4
	keyFix    = "on the host, give the key file to root (chown root:root) and close it to everybody else (chmod 0400), then restart the container"
)

// errKeyReadable is drs's refusal of an App key the code of every repository
// could take.
var errKeyReadable = errors.New("the code a run starts can read the GitHub App's private key, which opens every repository of the installation")

// checkKeyReach refuses app's key file when a run could open it, or warns
// about it where ALLOW_READABLE_APP_KEY is true. Every run has the same
// access to it: a UID no account names, and no group. So one try as w, the
// discovery run's worker, answers for all, whatever grants the access: a
// mode, an access-control list, or a folder above it.
func checkKeyReach(ctx context.Context, app *appConfig, w worker) error {
	if app == nil {
		return nil
	}
	allowed, _, err := envx.BoolStrict(envx.K(envAllowReadableKey))
	if err != nil {
		slog.Error("setting refused", "error", err, "hint", "set it to true or false, or remove it")
		return err
	}
	readable, err := workerCanRead(ctx, w, app.keyFile)
	switch {
	case err != nil:
		slog.Error("github app key not checked", "path", app.keyFile, "error", err,
			"hint", "drs opens the key file once as the user of a run, to see that no run can read it; give the container the capabilities compose.yaml lists")
		return err
	case !readable:
		return nil
	case allowed:
		slog.Warn("every run can read the github app key", "path", app.keyFile, "setting", envAllowReadableKey, "fix", keyFix)
		return nil
	}
	slog.Error("github app key refused", "path", app.keyFile, "error", errKeyReadable,
		"hint", keyFix+"; "+envAllowReadableKey+"=true starts drs all the same, with a warning")
	return errKeyReadable
}

// workerCanRead reports whether w can open path, asked of a child running as
// w. A child that gives neither answer is an error. Under drs's own UID, which
// loadUIDRange refuses and only a test's worker has, there is nothing to ask.
func workerCanRead(ctx context.Context, w worker, path string) (bool, error) {
	if int(w.uid) == os.Geteuid() {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, fsCallBudget)
	defer cancel()
	cmd, _, err := asWorker(ctx, w.uid, w.gid, "can-read", path)
	if err != nil {
		return false, err
	}
	err = cmd.Run()
	if err == nil {
		return true, nil
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == keyClosed {
		return false, nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return false, fmt.Errorf("open it as UID %d: %w", w.uid, err)
}

// canRead is the can-read subcommand, which drs runs as a worker UID: exit
// code 0 when that UID can open args' one path, keyClosed when it cannot. It
// refuses UID 0, whose answer says nothing about a run.
func canRead(args []string) int {
	if len(args) != 1 || os.Geteuid() == 0 {
		slog.Error("can-read takes one path and runs only as a repository UID")
		return workerRefused
	}
	watchStopLine()
	f, err := os.Open(args[0]) //nolint:gosec // drs passes the App key's own path
	if err != nil {
		return keyClosed
	}
	_ = f.Close()
	return 0
}
