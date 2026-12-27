package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/health/v2"
)

func main() {
	setupLogger()

	cmd := "daemon"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}

	switch cmd {
	case "health":
		// Another UID that could write the marker's directory could plant a
		// healthy verdict there.
		reach, err := filesafe.CheckDataDir(runtimeRoot)
		if err == nil {
			err = refuseReach(reach)
		}
		if err != nil {
			slog.Error("health marker directory refused", "path", runtimeRoot, "error", err)
			os.Exit(1)
		}
		health.RunProbe(healthMarkerPath(), health.WithMaxAge(probeLease()))
	case "daemon":
		if err := runDaemon(context.Background(), socketPath(), renovateCommand); err != nil {
			os.Exit(1)
		}
	case "run":
		os.Exit(runClient(socketPath(), os.Args[2:]))
	case "clean":
		os.Exit(cleanOwnState(os.Args[2:]))
	case "can":
		os.Exit(canUse(os.Args[2:]))
	case "sweep":
		os.Exit(sweepUID(os.Args[2:]))
	case "worker":
		os.Exit(runWorker(os.Args[2:]))
	default:
		slog.Error("unknown subcommand", "command", cmd, "valid", "daemon, run, health, clean, can, sweep, worker")
		os.Exit(2)
	}
}
