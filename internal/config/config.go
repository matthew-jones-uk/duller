// Package config reads duller's settings from flags, DULLER_* environment
// variables and per-container labels.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/matthew-jones-uk/duller/internal/version"
)

// Container labels.
const (
	LabelEnable     = "duller.enable"
	LabelMinAge     = "duller.min-age"
	LabelConstraint = "duller.constraint"
	LabelKeepVols   = "duller.keep-anonymous-volumes"
)

// Config holds the global settings.
type Config struct {
	MinAge        time.Duration
	All           bool
	DryRun        bool
	Interval      time.Duration
	Cleanup       bool
	KeepVolumes   bool
	HealthTimeout time.Duration
	LogFormat     string
	LogLevel      string

	MetricsAddr string // serve /metrics here; requires Interval
	MetricsFile string // write metrics here after each run

	TelegramToken  string // from DULLER_TELEGRAM_TOKEN only, to keep it out of ps
	TelegramChatID string
	TelegramDryRun bool // also message would-be updates on dry runs
}

// Telegram reports whether Telegram messages are configured.
func (c Config) Telegram() bool { return c.TelegramToken != "" }

// ErrHelp is returned when -h or --help was given.
var ErrHelp = flag.ErrHelp

// Load parses args, with DULLER_<FLAG_NAME> environment variables as
// defaults (e.g. DULLER_MIN_AGE=3d). Flags win over the environment.
func Load(args []string, getenv func(string) string, usageOut io.Writer) (Config, error) {
	c := Config{MinAge: 72 * time.Hour, HealthTimeout: 30 * time.Second}
	fs := flag.NewFlagSet("duller", flag.ContinueOnError)
	fs.SetOutput(usageOut)
	fs.Var((*duration)(&c.MinAge), "min-age", "minimum time since an image was built before it is deployed (e.g. 72h, 3d)")
	fs.BoolVar(&c.All, "all", false, "manage every running container, not only those labeled "+LabelEnable+"=true")
	fs.BoolVar(&c.DryRun, "dry-run", false, "report what would be updated without changing anything")
	fs.Var((*duration)(&c.Interval), "interval", "repeat every interval instead of running once (e.g. 6h)")
	fs.BoolVar(&c.Cleanup, "cleanup", false, "remove the old image after a successful update")
	fs.BoolVar(&c.KeepVolumes, "keep-anonymous-volumes", false, "update containers with anonymous volumes, reattaching those volumes to the new container (otherwise such containers are skipped)")
	fs.Var((*duration)(&c.HealthTimeout), "health-timeout", "how long a new container must stay running, or has to become healthy")
	fs.StringVar(&c.LogFormat, "log-format", "text", "log format: text or json")
	fs.StringVar(&c.LogLevel, "log-level", "info", "log level: debug, info, warn or error")
	fs.StringVar(&c.MetricsAddr, "metrics-addr", "", "serve Prometheus metrics at http://<addr>/metrics, e.g. :9090 (requires --interval)")
	fs.StringVar(&c.MetricsFile, "metrics-file", "", "write Prometheus metrics to this file after each run, for node_exporter's textfile collector")
	fs.StringVar(&c.TelegramChatID, "telegram-chat-id", "", "Telegram chat to message about updates and failures (the bot token is read from DULLER_TELEGRAM_TOKEN)")
	fs.BoolVar(&c.TelegramDryRun, "telegram-dry-run", false, "on dry runs, also message the updates that would be made")
	fs.Usage = func() {
		fmt.Fprintf(usageOut, "Usage: duller [flags]\n\nUpdates running Docker containers to images at least --min-age old.\nEvery flag can also be set as DULLER_<NAME>, e.g. DULLER_MIN_AGE=3d.\n\nContainer labels:\n  %s=true|false   opt in or out\n  %s=<duration>  override --min-age\n  %s=<expr>   allowed versions, e.g. \">=16.2 <18\" (default: same major)\n  %s=true|false   override --keep-anonymous-volumes\n\nFlags:\n", LabelEnable, LabelMinAge, LabelConstraint, LabelKeepVols)
		fs.PrintDefaults()
	}

	var envErrs []error
	fs.VisitAll(func(f *flag.Flag) {
		name := "DULLER_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if v := getenv(name); v != "" {
			if err := f.Value.Set(v); err != nil {
				envErrs = append(envErrs, fmt.Errorf("%s: %w", name, err))
			}
		}
	})
	if err := errors.Join(envErrs...); err != nil {
		return Config{}, err
	}
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if c.LogFormat != "text" && c.LogFormat != "json" {
		return Config{}, fmt.Errorf("invalid --log-format %q", c.LogFormat)
	}
	if c.MinAge < 0 || c.Interval < 0 || c.HealthTimeout < 0 {
		return Config{}, fmt.Errorf("durations must not be negative")
	}
	if c.MetricsAddr != "" && c.Interval == 0 {
		return Config{}, fmt.Errorf("--metrics-addr needs --interval: a single run exits before it can be scraped (use --metrics-file instead)")
	}
	c.TelegramToken = getenv("DULLER_TELEGRAM_TOKEN")
	if (c.TelegramToken == "") != (c.TelegramChatID == "") {
		return Config{}, fmt.Errorf("Telegram needs both DULLER_TELEGRAM_TOKEN and --telegram-chat-id (DULLER_TELEGRAM_CHAT_ID)")
	}
	return c, nil
}

// Container holds the settings for one container.
type Container struct {
	Enabled     bool
	MinAge      time.Duration
	Constraint  *version.Constraint // nil means the default scope
	KeepVolumes bool
}

// ForContainer applies a container's labels on top of the global settings.
// An explicit duller.enable=false opts out even with --all.
func (c Config) ForContainer(labels map[string]string) (Container, error) {
	out := Container{Enabled: c.All, MinAge: c.MinAge, KeepVolumes: c.KeepVolumes}
	if v, ok := labels[LabelEnable]; ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return out, fmt.Errorf("label %s: %w", LabelEnable, err)
		}
		out.Enabled = b
	}
	if v, ok := labels[LabelKeepVols]; ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return out, fmt.Errorf("label %s: %w", LabelKeepVols, err)
		}
		out.KeepVolumes = b
	}
	if v, ok := labels[LabelMinAge]; ok {
		if err := (*duration)(&out.MinAge).Set(v); err != nil {
			return out, fmt.Errorf("label %s: %w", LabelMinAge, err)
		}
	}
	if v, ok := labels[LabelConstraint]; ok {
		con, err := version.ParseConstraint(v)
		if err != nil {
			return out, fmt.Errorf("label %s: %w", LabelConstraint, err)
		}
		out.Constraint = &con
	}
	return out, nil
}

// duration is a flag.Value accepting time.ParseDuration syntax plus whole
// days ("3d") and weeks ("2w").
type duration time.Duration

func (d *duration) String() string {
	if d == nil {
		return "0s"
	}
	return time.Duration(*d).String()
}

func (d *duration) Set(s string) error {
	for suffix, unit := range map[string]time.Duration{"d": 24 * time.Hour, "w": 7 * 24 * time.Hour} {
		if n, ok := strings.CutSuffix(s, suffix); ok {
			v, err := strconv.ParseFloat(n, 64)
			if err != nil {
				return fmt.Errorf("invalid duration %q", s)
			}
			*d = duration(v * float64(unit))
			return nil
		}
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q", s)
	}
	*d = duration(v)
	return nil
}
