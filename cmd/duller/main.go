// Command duller updates running Docker containers to newer images, but only
// once those images are at least a minimum age.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/matthew-jones-uk/duller/internal/config"
	"github.com/matthew-jones-uk/duller/internal/docker"
	"github.com/matthew-jones-uk/duller/internal/metrics"
	"github.com/matthew-jones-uk/duller/internal/registry"
	"github.com/matthew-jones-uk/duller/internal/telegram"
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

	var tg *telegram.Client
	if cfg.Telegram() {
		tg = &telegram.Client{Token: cfg.TelegramToken, ChatID: cfg.TelegramChatID}
	}
	notify := func(text string) {
		if tg == nil || text == "" {
			return
		}
		sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := tg.Send(sendCtx, text); err != nil {
			log.Error("telegram message not sent", "error", err)
		}
	}
	startupFailed := func(msg string, err error) int {
		log.Error(msg, "error", err)
		notify(telegram.StartupFailure(fmt.Errorf("%s: %w", msg, err)))
		return exitConfig
	}

	dc, err := docker.New(log)
	if err != nil {
		return startupFailed("connect to Docker", err)
	}
	defer dc.Close()
	platform, err := dc.Platform(ctx)
	if err != nil {
		return startupFailed("connect to Docker", err)
	}

	self, err := docker.SelfID()
	if err != nil {
		return startupFailed("find own container", err)
	}
	if self != "" {
		log.Info("running in a container; it will be skipped", "id", self)
	}

	m := metrics.New()
	if cfg.MetricsAddr != "" {
		ln, err := net.Listen("tcp", cfg.MetricsAddr)
		if err != nil {
			return startupFailed("serve metrics", err)
		}
		log.Info("serving metrics", "addr", ln.Addr().String()+"/metrics")
		go func() {
			if err := m.Serve(ctx, ln); err != nil {
				log.Error("metrics server stopped", "error", err)
			}
		}()
	}

	u := &updater.Updater{
		Docker: dc,
		// regclient logs a lot at info; keep its warnings and errors only.
		Registry: registry.New(platform, newLogger(cfg.LogFormat, max(level, slog.LevelWarn))),
		Config:   cfg,
		Log:      log,
		SelfID:   self,
	}
	log.Info("starting", "platform", platform, "min_age", cfg.MinAge, "all", cfg.All, "dry_run", cfg.DryRun,
		"interval", cfg.Interval, "telegram", tg != nil)

	for {
		rep := u.Run(ctx)
		if ctx.Err() != nil {
			log.Info("interrupted")
			return exitOK
		}
		if rep.Err != nil {
			log.Error("run failed", "error", rep.Err)
		} else {
			log.Info("run finished", "managed", len(rep.Results), "failed", rep.Failed(), "duration", rep.Duration.Round(time.Millisecond))
		}

		m.Record(rep)
		var next time.Time
		if cfg.Interval > 0 {
			next = time.Now().Add(cfg.Interval)
			m.SetNextRun(next)
		}
		if cfg.MetricsFile != "" {
			if err := m.WriteFile(cfg.MetricsFile); err != nil {
				log.Error("write metrics file", "error", err)
			}
		}
		notify(telegram.Message(rep, cfg.DryRun && cfg.TelegramDryRun, time.Now()))

		if cfg.Interval == 0 {
			if !rep.OK() {
				return exitFailed
			}
			return exitOK
		}
		log.Info("sleeping until next run", "next_run", next.Format(time.RFC3339), "interval", cfg.Interval)
		select {
		case <-ctx.Done():
			log.Info("interrupted")
			return exitOK
		case <-time.After(time.Until(next)):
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
