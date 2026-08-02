// Command routerd is the privileged router daemon.
//
// It owns everything that needs root: netlink, nftables, systemd units, the
// credential database, and the administrator password verifier. It exposes a
// Unix socket that the unprivileged console calls, and nothing else. There is
// no listening TCP port here at all.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/coreos/go-systemd/v22/daemon"

	"github.com/codelif/pi-router/internal/config"
	routerdaemon "github.com/codelif/pi-router/internal/daemon"
)

// Set at build time via -ldflags.
var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	var (
		configPath  = flag.String("config", "/etc/pi-router/router.toml", "site configuration file")
		logLevel    = flag.String("log-level", "info", "log level: debug, info, warn, error")
		showVersion = flag.Bool("version", false, "print the version and exit")
		consoleUser = flag.String("console-user", routerdaemon.ConsoleUser,
			"account permitted on the control socket")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("routerd %s (%s, built %s)\n", version, commit, buildDate)
		return
	}

	logger := newLogger(*logLevel)
	slog.SetDefault(logger)

	if err := run(logger, *configPath, *consoleUser); err != nil {
		logger.Error("routerd is exiting", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, configPath, consoleUser string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}

	// Secrets are optional at startup: the daemon can run, account for
	// traffic, and serve the console without them. Refusing to start would
	// also take away the interface an operator would use to fix the problem.
	secrets, err := config.LoadSecrets(cfg.Paths.Secrets)
	if err != nil {
		logger.Warn("secrets are unavailable; convergence will be limited", "error", err)
	} else if missing := cfg.Missing(secrets); len(missing) > 0 {
		logger.Warn("some referenced secrets are not defined", "missing", missing)
	}

	// Handle signals before any long-running work, so an early SIGTERM during
	// startup is honoured rather than killing the process mid-initialisation.
	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	service, err := routerdaemon.New(ctx, routerdaemon.Options{
		Config:      cfg,
		Secrets:     secrets,
		Version:     version,
		Logger:      logger,
		ConsoleUser: consoleUser,
	})
	if err != nil {
		return err
	}
	defer service.Close()

	generated, err := service.Bootstrap(ctx)
	if err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}
	if generated != "" {
		// Written to the journal rather than a file: it is needed exactly
		// once, and a file containing the administrator password tends to
		// outlive its usefulness by years.
		logger.Warn("generated an initial administrator password; "+
			"sign in and change it immediately",
			"password", generated)
	}

	logger.Info("routerd started",
		"version", version,
		"socket", cfg.Paths.Socket,
		"uplink", cfg.Uplink.Interface,
		"downstream", cfg.Downstream.Interface,
		"captive", cfg.Captive.Driver,
		"egress", cfg.Egress.Mode)

	// Tell systemd we are ready only once the socket is bound and the
	// supervisor is about to run, so units ordered after us do not start
	// against a daemon that cannot yet answer.
	daemon.SdNotify(false, daemon.SdNotifyReady)

	runErr := service.Run(ctx)

	daemon.SdNotify(false, daemon.SdNotifyStopping)
	logger.Info("routerd stopped")
	return runErr
}

func newLogger(level string) *slog.Logger {
	var parsed slog.Level
	switch level {
	case "debug":
		parsed = slog.LevelDebug
	case "warn":
		parsed = slog.LevelWarn
	case "error":
		parsed = slog.LevelError
	default:
		parsed = slog.LevelInfo
	}

	// systemd captures stderr into the journal and applies its own
	// timestamps, so emitting our own would duplicate them in every line.
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: parsed,
		ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
			if len(groups) == 0 && attr.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return attr
		},
	}))
}
