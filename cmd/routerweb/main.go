// Command routerweb serves the router console.
//
// It runs as an unprivileged account with no database handle, no encryption
// key, and no password verifier. Everything privileged is a named method call
// over the control socket, which the daemon authorises from this process's
// kernel-supplied identity.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	sdaemon "github.com/coreos/go-systemd/v22/daemon"

	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/ipc"
	"github.com/codelif/pi-router/web"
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
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("routerweb %s (%s, built %s)\n", version, commit, buildDate)
		return
	}

	logger := newLogger(*logLevel)
	slog.SetDefault(logger)

	if err := run(logger, *configPath); err != nil {
		logger.Error("routerweb is exiting", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	client := ipc.NewClient(cfg.Paths.Socket)
	defer client.Close()

	// Wait for the daemon rather than exiting. On a cold boot both units come
	// up together and losing the race would leave the console in a restart
	// loop precisely when an operator wants to look at it.
	if err := waitForDaemon(ctx, client, logger); err != nil {
		return err
	}

	server, err := web.New(web.Options{
		Config:  cfg,
		Client:  client,
		Version: version,
		Logger:  logger,
	})
	if err != nil {
		return err
	}

	logger.Info("routerweb started", "version", version, "listen", cfg.Web.Listen)
	sdaemon.SdNotify(false, sdaemon.SdNotifyReady)

	runErr := server.Run(ctx)

	sdaemon.SdNotify(false, sdaemon.SdNotifyStopping)
	logger.Info("routerweb stopped")
	return runErr
}

// waitForDaemon blocks until the control socket answers.
func waitForDaemon(ctx context.Context, client *ipc.Client, logger *slog.Logger) error {
	deadline := time.Now().Add(60 * time.Second)
	var logged bool

	for {
		if err := client.Ping(ctx); err == nil {
			return nil
		} else if !logged {
			logger.Info("waiting for the router daemon", "error", err)
			logged = true
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("the router daemon did not become reachable within 60s")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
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
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: parsed,
		ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
			// systemd applies its own timestamps in the journal.
			if len(groups) == 0 && attr.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return attr
		},
	}))
}
