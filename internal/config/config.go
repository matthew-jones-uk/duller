// Package config reads duller's settings from flags, DULLER_* environment
// variables, an optional YAML config file and per-container labels.
//
// Precedence, highest first: flags, environment, config file, defaults. For
// one container: its labels, then its entry in the config file's
// "containers" section, then the global settings.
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
	LabelEnable      = "duller.enable"
	LabelMinAge      = "duller.min-age"
	LabelConstraint  = "duller.constraint"
	LabelKeepVols    = "duller.keep-anonymous-volumes"
	LabelDiscardVols = "duller.discard-anonymous-volumes"
	LabelRollback    = "duller.rollback"
	LabelTagScheme   = "duller.tag-scheme"
	LabelHealth      = "duller.health-timeout"
)

// Config holds the global settings.
type Config struct {
	MinAge         time.Duration
	All            bool
	DryRun         bool
	Interval       time.Duration
	Cleanup        bool
	KeepVolumes    bool
	DiscardVolumes bool
	Rollback       bool
	HealthTimeout  time.Duration
	LogFormat      string
	LogLevel       string

	MetricsAddr string // serve /metrics here; requires Interval
	MetricsFile string // write metrics here after each run

	TelegramToken  string // from DULLER_TELEGRAM_TOKEN or the config file, never a flag (keeps it out of ps)
	TelegramChatID string
	TelegramDryRun bool // also message would-be updates on dry runs

	ConfigFile string
	// containers holds per-container settings from the config file, by
	// container name, expressed as the equivalent labels.
	containers map[string]map[string]string
}

// Telegram reports whether Telegram messages are configured.
func (c Config) Telegram() bool { return c.TelegramToken != "" }

// ErrHelp is returned when -h or --help was given.
var ErrHelp = flag.ErrHelp

// Load reads the settings: flags in args win over DULLER_<FLAG_NAME>
// environment variables (e.g. DULLER_MIN_AGE=3d), which win over the config
// file given by --config or DULLER_CONFIG.
func Load(args []string, getenv func(string) string, usageOut io.Writer) (Config, error) {
	c := Config{HealthTimeout: 30 * time.Second, Rollback: true}
	fs := flag.NewFlagSet("duller", flag.ContinueOnError)
	fs.SetOutput(usageOut)
	fs.Var((*duration)(&c.MinAge), "min-age", "minimum time since an image was built before it is deployed, e.g. 72h, 3d (default: none, update as soon as a newer image exists)")
	fs.BoolVar(&c.All, "all", false, "manage every running container, not only those labeled "+LabelEnable+"=true")
	fs.BoolVar(&c.DryRun, "dry-run", false, "report what would be updated without changing anything")
	fs.Var((*duration)(&c.Interval), "interval", "repeat every interval instead of running once (e.g. 6h)")
	fs.BoolVar(&c.Cleanup, "cleanup", false, "remove the old image after a successful update")
	fs.BoolVar(&c.KeepVolumes, "keep-anonymous-volumes", false, "update containers with anonymous volumes, reattaching those volumes to the new container (otherwise such containers are skipped)")
	fs.BoolVar(&c.DiscardVolumes, "discard-anonymous-volumes", false, "update containers with anonymous volumes, giving the new container fresh ones and deleting the old ones after a successful update (their contents are lost)")
	fs.BoolVar(&c.Rollback, "rollback", true, "restore the old container if the new one fails to start or become healthy; with --rollback=false the new container is left in place and the old one kept stopped")
	fs.Var((*duration)(&c.HealthTimeout), "health-timeout", "how long a new container must stay running, or has to become healthy")
	fs.StringVar(&c.LogFormat, "log-format", "text", "log format: text or json")
	fs.StringVar(&c.LogLevel, "log-level", "info", "log level: debug, info, warn or error")
	fs.StringVar(&c.MetricsAddr, "metrics-addr", "", "serve Prometheus metrics at http://<addr>/metrics, e.g. :9090 (requires --interval)")
	fs.StringVar(&c.MetricsFile, "metrics-file", "", "write Prometheus metrics to this file after each run, for node_exporter's textfile collector")
	fs.StringVar(&c.TelegramChatID, "telegram-chat-id", "", "Telegram chat to message about updates and failures (the bot token comes from DULLER_TELEGRAM_TOKEN or telegram.token in the config file)")
	fs.BoolVar(&c.TelegramDryRun, "telegram-dry-run", false, "on dry runs, also message the updates that would be made")
	fs.StringVar(&c.ConfigFile, "config", "", "YAML (or JSON) config file; flags and DULLER_* environment variables override it")
	fs.Usage = func() {
		fmt.Fprintf(usageOut, "Usage: duller [flags]\n\nUpdates running Docker containers to newer images, optionally only once those\nimages are at least --min-age old.\nEvery flag can also be set as DULLER_<NAME>, e.g. DULLER_MIN_AGE=3d, or in a\nYAML config file (--config); flags win over the environment, which wins over\nthe file.\n\nContainer labels:\n  %s=true|false   opt in or out\n  %s=<duration>  override --min-age\n  %s=<expr>   allowed versions, e.g. \">=16.2 <18\" (default: same major)\n  %s=true|false   override --keep-anonymous-volumes\n  %s=true|false   override --discard-anonymous-volumes\n  %s=true|false   override --rollback\n  %s=<name>     force a tag format: %s (default: guessed from the image name)\n  %s=<duration>  override --health-timeout\n\nFlags:\n", LabelEnable, LabelMinAge, LabelConstraint, LabelKeepVols, LabelDiscardVols, LabelRollback, LabelTagScheme, strings.Join(version.SchemeNames(), ", "), LabelHealth)
		fs.PrintDefaults()
	}

	path, err := configPath(args, getenv)
	if err != nil {
		return Config{}, err
	}
	var fileToken string
	if path != "" {
		fc, err := readFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("config file: %w", err)
		}
		var errs []error
		for name, v := range fc.flagValues() {
			if v != nil {
				if err := fs.Set(name, string(*v)); err != nil {
					errs = append(errs, fmt.Errorf("config file %s: %s: %w", path, name, err))
				}
			}
		}
		if err := errors.Join(errs...); err != nil {
			return Config{}, err
		}
		if fc.Telegram.Token != nil {
			fileToken = string(*fc.Telegram.Token)
		}
		c.containers = map[string]map[string]string{}
		for name, cf := range fc.Containers {
			labels := cf.labels()
			if err := applyLabels(&Container{}, labels, "config file "+path+": containers."+name); err != nil {
				return Config{}, err
			}
			c.containers[name] = labels
		}
		c.ConfigFile = path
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
	if c.TelegramToken == "" {
		c.TelegramToken = fileToken
	}
	if (c.TelegramToken == "") != (c.TelegramChatID == "") {
		return Config{}, fmt.Errorf("Telegram needs both a bot token (DULLER_TELEGRAM_TOKEN or telegram.token in the config file) and a chat ID (--telegram-chat-id, DULLER_TELEGRAM_CHAT_ID or telegram.chat-id)")
	}
	return c, nil
}

// Container holds the settings for one container.
type Container struct {
	Enabled        bool
	MinAge         time.Duration
	Constraint     *version.Constraint // nil means the default scope
	KeepVolumes    bool
	DiscardVolumes bool
	Rollback       bool
	TagScheme      string // forced tag scheme; "" picks automatically
	// HealthTimeout is how long the new container has to become healthy (or,
	// without a healthcheck, must stay running).
	HealthTimeout time.Duration
}

// ForContainer works out the settings for the container called name: the
// global settings, then its entry in the config file, then its labels.
// An explicit enable=false opts out even with --all.
func (c Config) ForContainer(name string, labels map[string]string) (Container, error) {
	out := Container{Enabled: c.All, MinAge: c.MinAge, KeepVolumes: c.KeepVolumes, DiscardVolumes: c.DiscardVolumes, Rollback: c.Rollback, HealthTimeout: c.HealthTimeout}
	if fileLabels, ok := c.containers[name]; ok {
		if err := applyLabels(&out, fileLabels, "config file: containers."+name); err != nil {
			return out, err
		}
	}
	if err := applyLabels(&out, labels, ""); err != nil {
		return out, err
	}
	if out.KeepVolumes && out.DiscardVolumes {
		return out, fmt.Errorf("both keep-anonymous-volumes and discard-anonymous-volumes are enabled; set one of them to false")
	}
	return out, nil
}

// applyLabels applies duller.* labels to out. source names where they came
// from for errors; empty means container labels.
func applyLabels(out *Container, labels map[string]string, source string) error {
	wrap := func(label string, err error) error {
		if source == "" {
			return fmt.Errorf("label %s: %w", label, err)
		}
		return fmt.Errorf("%s: %s: %w", source, strings.TrimPrefix(label, "duller."), err)
	}
	if v, ok := labels[LabelEnable]; ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return wrap(LabelEnable, err)
		}
		out.Enabled = b
	}
	if v, ok := labels[LabelKeepVols]; ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return wrap(LabelKeepVols, err)
		}
		out.KeepVolumes = b
	}
	if v, ok := labels[LabelDiscardVols]; ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return wrap(LabelDiscardVols, err)
		}
		out.DiscardVolumes = b
	}
	if v, ok := labels[LabelRollback]; ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return wrap(LabelRollback, err)
		}
		out.Rollback = b
	}
	if v, ok := labels[LabelTagScheme]; ok {
		if _, known := version.SchemeByName(v); !known {
			return wrap(LabelTagScheme, fmt.Errorf("unknown tag scheme %q (known: %s)", v, strings.Join(version.SchemeNames(), ", ")))
		}
		out.TagScheme = v
	}
	if v, ok := labels[LabelMinAge]; ok {
		if err := (*duration)(&out.MinAge).Set(v); err != nil {
			return wrap(LabelMinAge, err)
		}
	}
	if v, ok := labels[LabelHealth]; ok {
		if err := (*duration)(&out.HealthTimeout).Set(v); err != nil {
			return wrap(LabelHealth, err)
		}
		if out.HealthTimeout <= 0 {
			return wrap(LabelHealth, fmt.Errorf("must be positive, got %q", v))
		}
	}
	if v, ok := labels[LabelConstraint]; ok {
		con, err := version.ParseConstraint(v)
		if err != nil {
			return wrap(LabelConstraint, err)
		}
		out.Constraint = &con
	}
	return nil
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
