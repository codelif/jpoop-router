// Command pingrelay is the ping helper on the tunnel's far end. It listens on
// loopback only; the router reaches it through the tunnel. See
// internal/pingrelay.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/codelif/pi-router/internal/pingrelay"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:24445", "address to serve the router on")
	timeout := flag.Duration("timeout", 3*time.Second, "how long to wait for a reply")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	server := &pingrelay.Server{Listen: *listen, Timeout: *timeout, Log: log}
	if err := server.Run(ctx); err != nil {
		log.Error("ping relay stopped", "error", err)
		os.Exit(1)
	}
}
