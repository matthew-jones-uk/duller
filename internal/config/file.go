package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"go.yaml.in/yaml/v3"
)

// scalar is any YAML scalar (string, number or boolean), kept as text so it
// goes through the same parsing as the matching flag.
type scalar string

func (s *scalar) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: expected a single value", n.Line)
	}
	*s = scalar(n.Value)
	return nil
}

// fileConfig is the config file layout. Keys match the flag names.
type fileConfig struct {
	MinAge        *scalar `yaml:"min-age"`
	All           *scalar `yaml:"all"`
	DryRun        *scalar `yaml:"dry-run"`
	Interval      *scalar `yaml:"interval"`
	Cleanup       *scalar `yaml:"cleanup"`
	KeepVolumes   *scalar `yaml:"keep-anonymous-volumes"`
	DiscardVols   *scalar `yaml:"discard-anonymous-volumes"`
	Rollback      *scalar `yaml:"rollback"`
	HealthTimeout *scalar `yaml:"health-timeout"`
	LogFormat     *scalar `yaml:"log-format"`
	LogLevel      *scalar `yaml:"log-level"`

	Metrics struct {
		Addr *scalar `yaml:"addr"`
		File *scalar `yaml:"file"`
	} `yaml:"metrics"`

	Telegram struct {
		ChatID *scalar `yaml:"chat-id"`
		Token  *scalar `yaml:"token"`
		DryRun *scalar `yaml:"dry-run"`
	} `yaml:"telegram"`

	// Containers holds per-container settings by container name. Labels on
	// the container take precedence.
	Containers map[string]containerFile `yaml:"containers"`
}

type containerFile struct {
	Enable      *scalar `yaml:"enable"`
	MinAge      *scalar `yaml:"min-age"`
	Constraint  *scalar `yaml:"constraint"`
	KeepVolumes *scalar `yaml:"keep-anonymous-volumes"`
	DiscardVols *scalar `yaml:"discard-anonymous-volumes"`
	Rollback    *scalar `yaml:"rollback"`
	TagScheme   *scalar `yaml:"tag-scheme"`
	Health      *scalar `yaml:"health-timeout"`
}

// flagValues maps flag names to the values set in the file.
func (f *fileConfig) flagValues() map[string]*scalar {
	return map[string]*scalar{
		"min-age":                   f.MinAge,
		"all":                       f.All,
		"dry-run":                   f.DryRun,
		"interval":                  f.Interval,
		"cleanup":                   f.Cleanup,
		"keep-anonymous-volumes":    f.KeepVolumes,
		"discard-anonymous-volumes": f.DiscardVols,
		"rollback":                  f.Rollback,
		"health-timeout":            f.HealthTimeout,
		"log-format":                f.LogFormat,
		"log-level":                 f.LogLevel,
		"metrics-addr":              f.Metrics.Addr,
		"metrics-file":              f.Metrics.File,
		"telegram-chat-id":          f.Telegram.ChatID,
		"telegram-dry-run":          f.Telegram.DryRun,
	}
}

// labels expresses a container entry as the equivalent container labels, so
// both go through the same parsing.
func (cf containerFile) labels() map[string]string {
	out := map[string]string{}
	for label, v := range map[string]*scalar{
		LabelEnable:      cf.Enable,
		LabelMinAge:      cf.MinAge,
		LabelConstraint:  cf.Constraint,
		LabelKeepVols:    cf.KeepVolumes,
		LabelDiscardVols: cf.DiscardVols,
		LabelRollback:    cf.Rollback,
		LabelTagScheme:   cf.TagScheme,
		LabelHealth:      cf.Health,
	} {
		if v != nil {
			out[label] = string(*v)
		}
	}
	return out
}

// readFile parses a YAML (or JSON) config file, rejecting unknown keys.
func readFile(path string) (*fileConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fc fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&fc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &fc, nil
}

// configPath finds --config in args (any of -config, --config, with = or a
// separate value), falling back to DULLER_CONFIG.
func configPath(args []string, getenv func(string) string) (string, error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		name := strings.TrimLeft(a, "-")
		if name == a {
			continue // not a flag
		}
		if v, ok := strings.CutPrefix(name, "config="); ok {
			return v, nil
		}
		if name == "config" {
			if i+1 >= len(args) {
				return "", fmt.Errorf("flag needs an argument: --config")
			}
			return args[i+1], nil
		}
	}
	return getenv("DULLER_CONFIG"), nil
}
