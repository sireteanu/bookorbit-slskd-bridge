// bookorbit-slskd-bridge lets BookOrbit search and download books from Soulseek through slskd.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // the image has no time zone files

	"github.com/sireteanu/bookorbit-slskd-bridge/internal/config"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/jobs"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/slskd"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/web"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "The bridge can't start:\n"+err.Error())
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	level := slog.LevelInfo
	if cfg.Debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	log.Info("starting", "version", version, "settings", cfg.String())
	for _, dir := range []string{cfg.DataDir, cfg.DownloadDir} {
		if err := writable(dir); err != nil {
			return fmt.Errorf("can't write to %s; on the server, its folder must belong to user 99, group 100: %w", dir, err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := slskd.New(cfg.SlskdURL, cfg.SlskdKey)
	engine, err := jobs.New(cfg, client, log, time.Now)
	if err != nil {
		return err
	}
	go checkSlskd(ctx, client, log)

	srv := &http.Server{
		Addr: cfg.Listen, Handler: web.New(cfg, engine, client, log),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: cfg.SearchTime + 30*time.Second, IdleTimeout: 2 * time.Minute,
	}
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe() }()
	worked := make(chan struct{})
	go func() { engine.Run(ctx, 5*time.Second); close(worked) }()

	select {
	case err = <-served:
		stop()
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}
	<-worked
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// checkSlskd reports setup problems early. It keeps trying, because slskd may start later.
func checkSlskd(ctx context.Context, c *slskd.Client, log *slog.Logger) {
	for {
		v, err := c.Version(ctx)
		if err == nil {
			if ok, known := slskd.AtLeast(v, 0, 26); known && !ok {
				log.Error("slskd is too old: 0.26.0 or newer is needed to choose a folder for each download", "slskd", v)
			} else {
				log.Info("slskd found", "slskd", v)
			}
			return
		}
		log.Warn("slskd check failed, trying again in a minute", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func writable(dir string) error {
	f, err := os.CreateTemp(dir, ".write-test-*")
	if err != nil {
		return err
	}
	f.Close()
	return os.Remove(f.Name())
}

func healthcheck() int {
	addr := os.Getenv("LISTEN")
	if addr == "" {
		addr = ":9797"
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 1
	}
	c := http.Client{Timeout: 4 * time.Second}
	res, err := c.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return 1
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return 1
	}
	return 0
}
