// Command routercache serves the standalone VPS chunk cache.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/codelif/pi-router/internal/vpscache"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	configPath := flag.String("config", "/etc/pi-router/vps-cache.toml", "cache service configuration file")
	checkConfig := flag.Bool("check-config", false, "validate configuration and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "routercache: unexpected positional arguments")
		os.Exit(2)
	}
	if *showVersion {
		fmt.Printf("routercache %s (%s, built %s)\n", version, commit, buildDate)
		return
	}
	cfg, err := vpscache.LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "routercache:", err)
		os.Exit(1)
	}
	if *checkConfig {
		fmt.Println("configuration is valid")
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	service, err := vpscache.New(*cfg, nil, logger)
	if err != nil {
		logger.Error("routercache setup failed", "error", err)
		os.Exit(1)
	}
	defer service.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	logger.Info("routercache started", "listen", cfg.Listen, "origin", cfg.OriginURL)
	if err := service.Run(ctx); err != nil {
		logger.Error("routercache is exiting", "error", err)
		os.Exit(1)
	}
	logger.Info("routercache stopped")
}
