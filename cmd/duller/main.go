// Command duller updates running Docker containers to newer images, but only
// once those images are at least a minimum age.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/matthew-jones-uk/duller/internal/config"
	"github.com/matthew-jones-uk/duller/internal/docker"
	"github.com/matthew-jones-uk/duller/internal/registry"
	"github.com/matthew-jones-uk/duller/internal/updater"
)

// Exit codes.
const (
	exitOK     = 0
	exitFailed = 1 // at least one container failed to check or update
	exitConfig = 2 // bad configuration or no Docker connection
)

func main() {
	os.Exit(run())
}

func run() int {
	cfg, err := config.Load(os.Args[1:], os.Getenv, os.Stderr)
	if errors.Is(err, config.ErrHelp) {
		return exitOK
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "duller:", err)
		return exitConfig
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		fmt.Fprintln(os.Stderr, "duller: invalid --log-level:", cfg.LogLevel)
		return exitConfig
	}
	log := newLogger(cfg.LogFormat, level)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dc, err := docker.New(log)
	if err != nil {
		log.Error("connect to Docker", "error", err)
		return exitConfig
	}
	defer dc.Close()
	platform, err := dc.Platform(ctx)
	if err != nil {
		log.Error("connect to Docker", "error", err)
		return exitConfig
	}

	self, err := docker.SelfID()
	if err != nil {
		log.Error("find own container", "error", err)
		return exitConfig
	}
	if self != "" {
		log.Info("running in a container; it will be skipped", "id", self)
	}

	u := &updater.Updater{
		Docker: dc,
		// regclient logs a lot at info; keep its warnings and errors only.
		Registry: registry.New(platform, newLogger(cfg.LogFormat, max(level, slog.LevelWarn))),
		Config:   cfg,
		Log:      log,
		SelfID:   self,
	}
	log.Info("starting", "platform", platform, "min_age", cfg.MinAge, "all", cfg.All, "dry_run", cfg.DryRun, "interval", cfg.Interval)

	for {
		failed, err := u.Run(ctx)
		switch {
		case ctx.Err() != nil:
			log.Info("interrupted")
			return exitOK
		case err != nil:
			log.Error("run failed", "error", err)
		default:
			log.Info("run finished", "failed", failed)
		}
		if cfg.Interval == 0 {
			if err != nil || failed > 0 {
				return exitFailed
			}
			return exitOK
		}
		select {
		case <-ctx.Done():
			return exitOK
		case <-time.After(cfg.Interval):
		}
	}
}

func newLogger(format string, level slog.Level) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}
