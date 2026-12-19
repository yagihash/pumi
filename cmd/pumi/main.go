// Command pumi runs ephemeral GitHub Actions runners: runner scale sets of GitHub, whose runners are podman containers in
// an Incus VM, one container per job.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/pool"
)

// Set at build time with -ldflags "-X main.version=... -X main.commit=...".
var (
	version = "dev"
	commit  = ""
)

func main() {
	os.Exit(run())
}

func run() int {
	configPath := flag.String("config", "/etc/pumi/config.json", "path of the configuration file")
	check := flag.Bool("check", false, "validate the configuration and exit")
	debug := flag.Bool("debug", false, "log at debug level")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version, commit)
		return 0
	}

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Error("configuration", "path", *configPath, "error", err)
		return 2
	}
	if *check {
		fmt.Println("configuration OK")
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	m, err := pool.NewManager(cfg, log, version, commit)
	if err != nil {
		log.Error("start", "error", err)
		return 1
	}
	log.Info("pumi starting", "version", version, "commit", commit, "targets", len(cfg.Targets), "max_runners", cfg.MaxRunners, "vm", cfg.Incus.Instance)
	if err := m.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("pumi stopped", "error", err)
		return 1
	}
	log.Info("pumi stopped")
	return 0
}
