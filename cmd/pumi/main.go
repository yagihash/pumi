package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/yagihash/pumi/internal/config"
	"github.com/yagihash/pumi/internal/pool"
)

var (
	version = "dev"
	commit  = ""
)

// exitConfig is the exit status for a configuration that cannot be used (EX_CONFIG of sysexits.h; systemd shows it as
// 78/CONFIG). It has a status of its own so that the unit can tell it from the others (RestartPreventExitStatus=):
// starting pumi again does not mend its configuration. It must not be 2, which is also what the Go runtime exits with
// after a panic, and pumi has to be started again then.
const exitConfig = 78

const usage = `usage:
  pumi [-config path] [-check] [-debug] [-version]
  pumi delete-scale-set [-config path] -repository owner/name -scale-set name [-force] [-debug]
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "delete-scale-set" {
		return runDeleteScaleSet(args[1:], stdout, stderr)
	}
	return runServe(args, stdout, stderr)
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	return fs
}

func newLogger(stderr io.Writer, debug bool) *slog.Logger {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level}))
}

func runServe(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("pumi", stderr)
	configPath := fs.String("config", "/etc/pumi/config.json", "path of the configuration file")
	check := fs.Bool("check", false, "validate the configuration and exit")
	debug := fs.Bool("debug", false, "log at debug level")
	showVersion := fs.Bool("version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unknown command: %q\n", fs.Arg(0))
		fs.Usage()
		return 2
	}

	if *showVersion {
		fmt.Fprintln(stdout, version, commit)
		return 0
	}

	log := newLogger(stderr, *debug)

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Error("configuration", "path", *configPath, "error", err)
		return exitConfig
	}
	if *check {
		fmt.Fprintln(stdout, "configuration OK")
		return 0
	}

	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	ctx, drain, stop := handleSignals(sigs, log)
	defer stop()

	m, err := pool.NewManager(cfg, log, version, commit)
	if err != nil {
		log.Error("start", "error", err)
		return 1
	}
	log.Info("pumi starting", "version", version, "commit", commit, "targets", len(cfg.Targets), "auto_targets", cfg.AutoTargets.Enabled, "max_runners", cfg.MaxRunners, "vm", cfg.Incus.Instance)
	if err := m.Run(ctx, drain); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("pumi stopped", "error", err)
		return 1
	}
	log.Info("pumi stopped")
	return 0
}

// handleSignals turns the signals of sigs into how pumi stops. The first SIGTERM (systemctl stop or restart) closes
// drain: pumi takes no new jobs and waits for the running ones. SIGINT, or a second signal while pumi drains, ends ctx:
// pumi removes the runners at once.
func handleSignals(sigs <-chan os.Signal, log *slog.Logger) (context.Context, <-chan struct{}, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	drain := make(chan struct{})
	go func() {
		draining := false
		for {
			select {
			case <-ctx.Done():
				return
			case sig := <-sigs:
				if sig == syscall.SIGTERM && !draining {
					draining = true
					log.Info("stop requested; draining (send SIGTERM or SIGINT again to stop at once)", "signal", sig.String())
					close(drain)
					continue
				}
				log.Info("stopping at once", "signal", sig.String())
				cancel()
				return
			}
		}
	}()
	return ctx, drain, cancel
}

func runDeleteScaleSet(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("pumi delete-scale-set", stderr)
	configPath := fs.String("config", "/etc/pumi/config.json", "path of the configuration file")
	repository := fs.String("repository", "", "owner/name of the repository of the scale set")
	scaleSet := fs.String("scale-set", "", "name of the scale set to delete")
	force := fs.Bool("force", false, "delete the scale set even if runners are registered to it")
	debug := fs.Bool("debug", false, "log at debug level")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected arguments: %q\n", fs.Args())
		fs.Usage()
		return 2
	}

	log := newLogger(stderr, *debug)

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Error("configuration", "path", *configPath, "error", err)
		return exitConfig
	}
	req := pool.DeleteRequest{Repository: *repository, ScaleSet: *scaleSet, Force: *force}
	if err := req.Validate(cfg); err != nil {
		log.Error("delete-scale-set", "error", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	d, err := pool.NewClientDeleter(cfg, req.Repository, version, commit, log)
	if err != nil {
		log.Error("delete-scale-set", "error", err)
		return 1
	}
	ss, err := pool.DeleteScaleSet(ctx, d, req, log)
	if err != nil {
		log.Error("delete-scale-set", "repository", req.Repository, "scale_set", req.ScaleSet, "error", err)
		return 1
	}
	fmt.Fprintf(stdout, "deleted scale set %s (id %d) of %s\n", ss.Name, ss.ID, req.Repository)
	return 0
}
