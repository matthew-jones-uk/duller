package config

import (
	"io"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoad(t *testing.T) {
	c, err := Load(nil, env(nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.MinAge != 0 || c.All || c.DryRun || c.Interval != 0 {
		t.Errorf("defaults = %+v", c)
	}

	c, err = Load([]string{"--min-age", "12h"}, env(map[string]string{
		"DULLER_MIN_AGE":  "3d",
		"DULLER_ALL":      "true",
		"DULLER_INTERVAL": "1w",
	}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.MinAge != 12*time.Hour {
		t.Errorf("flag should override env: MinAge = %s", c.MinAge)
	}
	if !c.All || c.Interval != 7*24*time.Hour {
		t.Errorf("env not applied: %+v", c)
	}

	for _, args := range [][]string{{"--min-age", "soon"}, {"--log-format", "xml"}, {"extra"}} {
		if _, err := Load(args, env(nil), io.Discard); err == nil {
			t.Errorf("Load(%v) expected error", args)
		}
	}
	if _, err := Load(nil, env(map[string]string{"DULLER_MIN_AGE": "x"}), io.Discard); err == nil {
		t.Error("bad env value should fail")
	}

	if _, err := Load([]string{"--metrics-addr", ":9090"}, env(nil), io.Discard); err == nil {
		t.Error("--metrics-addr without --interval should fail")
	}
	if _, err := Load([]string{"--metrics-addr", ":9090", "--interval", "6h"}, env(nil), io.Discard); err != nil {
		t.Errorf("--metrics-addr with --interval: %v", err)
	}

	if _, err := Load(nil, env(map[string]string{"DULLER_TELEGRAM_TOKEN": "t"}), io.Discard); err == nil {
		t.Error("token without chat ID should fail")
	}
	if _, err := Load([]string{"--telegram-chat-id", "42"}, env(nil), io.Discard); err == nil {
		t.Error("chat ID without token should fail")
	}
	c, err = Load(nil, env(map[string]string{"DULLER_TELEGRAM_TOKEN": "t", "DULLER_TELEGRAM_CHAT_ID": "42"}), io.Discard)
	if err != nil || !c.Telegram() || c.TelegramChatID != "42" {
		t.Errorf("telegram from env: %+v %v", c, err)
	}
}

func TestForContainer(t *testing.T) {
	base := Config{MinAge: 72 * time.Hour}

	c, err := base.ForContainer("x", nil)
	if err != nil || c.Enabled {
		t.Errorf("unlabeled container should be disabled without --all: %+v %v", c, err)
	}

	all := base
	all.All = true
	if c, _ := all.ForContainer("x", map[string]string{LabelEnable: "false"}); c.Enabled {
		t.Error("explicit opt-out should win over --all")
	}

	c, err = base.ForContainer("x", map[string]string{
		LabelEnable:     "true",
		LabelMinAge:     "1.5d",
		LabelConstraint: ">=16.2 <18",
		LabelKeepVols:   "true",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !c.Enabled || c.MinAge != 36*time.Hour || c.Constraint == nil || !c.Constraint.Allows([]int{17}) || !c.KeepVolumes {
		t.Errorf("labels not applied: %+v", c)
	}

	for _, labels := range []map[string]string{
		{LabelEnable: "maybe"},
		{LabelMinAge: "soon"},
		{LabelConstraint: "~1"},
		{LabelKeepVols: "yes please"},
	} {
		if _, err := base.ForContainer("x", labels); err == nil {
			t.Errorf("ForContainer(%v) expected error", labels)
		}
	}
}

func TestRollbackSetting(t *testing.T) {
	c, err := Load(nil, env(nil), io.Discard)
	if err != nil || !c.Rollback {
		t.Fatalf("rollback should default to on: %+v %v", c, err)
	}
	if s, _ := c.ForContainer("x", nil); !s.Rollback {
		t.Error("container should inherit rollback on")
	}
	if s, _ := c.ForContainer("x", map[string]string{LabelRollback: "false"}); s.Rollback {
		t.Error("label should turn rollback off")
	}
	if _, err := c.ForContainer("x", map[string]string{LabelRollback: "nope"}); err == nil {
		t.Error("invalid rollback label should fail")
	}

	c, err = Load([]string{"--rollback=false"}, env(nil), io.Discard)
	if err != nil || c.Rollback {
		t.Fatalf("--rollback=false: %+v %v", c, err)
	}
	if s, _ := c.ForContainer("x", map[string]string{LabelRollback: "true"}); !s.Rollback {
		t.Error("label should turn rollback back on")
	}

	c, err = Load(nil, env(map[string]string{"DULLER_ROLLBACK": "false"}), io.Discard)
	if err != nil || c.Rollback {
		t.Errorf("DULLER_ROLLBACK=false: %+v %v", c, err)
	}
}

func TestTagSchemeSetting(t *testing.T) {
	var c Config
	if s, err := c.ForContainer("x", map[string]string{LabelTagScheme: "linuxserver"}); err != nil || s.TagScheme != "linuxserver" {
		t.Errorf("label: %+v %v", s, err)
	}
	if _, err := c.ForContainer("x", map[string]string{LabelTagScheme: "nope"}); err == nil || !strings.Contains(err.Error(), "known: linuxserver, hotio, default") {
		t.Errorf("unknown scheme error = %v", err)
	}
	path := writeConfig(t, "containers:\n  otherapp:\n    tag-scheme: hotio\n")
	c, err := Load([]string{"--config", path}, env(nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := c.ForContainer("otherapp", nil); s.TagScheme != "hotio" {
		t.Errorf("file tag-scheme = %q", s.TagScheme)
	}
	if _, err := Load([]string{"--config", writeConfig(t, "containers:\n  x:\n    tag-scheme: nope\n")}, env(nil), io.Discard); err == nil {
		t.Error("unknown scheme in config file should fail at startup")
	}
}

func TestHealthTimeoutSetting(t *testing.T) {
	c := Config{HealthTimeout: 30 * time.Second}
	if s, _ := c.ForContainer("x", nil); s.HealthTimeout != 30*time.Second {
		t.Errorf("default = %s", s.HealthTimeout)
	}
	if s, err := c.ForContainer("x", map[string]string{LabelHealth: "3m"}); err != nil || s.HealthTimeout != 3*time.Minute {
		t.Errorf("label: %+v %v", s, err)
	}
	for _, bad := range []string{"0s", "-5s", "soon"} {
		if _, err := c.ForContainer("x", map[string]string{LabelHealth: bad}); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
	path := writeConfig(t, "containers:\n  slow:\n    health-timeout: 2m\n")
	fc, err := Load([]string{"--config", path}, env(nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := fc.ForContainer("slow", nil); s.HealthTimeout != 2*time.Minute {
		t.Errorf("file = %s", s.HealthTimeout)
	}
	if s, _ := fc.ForContainer("slow", map[string]string{LabelHealth: "5m"}); s.HealthTimeout != 5*time.Minute {
		t.Errorf("label should win over file: %s", s.HealthTimeout)
	}
}

func TestDiscardVolumesSetting(t *testing.T) {
	var c Config
	if s, err := c.ForContainer("x", map[string]string{LabelDiscardVols: "true"}); err != nil || !s.DiscardVolumes || s.KeepVolumes {
		t.Errorf("label: %+v %v", s, err)
	}
	if _, err := c.ForContainer("x", map[string]string{LabelDiscardVols: "true", LabelKeepVols: "true"}); err == nil {
		t.Error("keep and discard together should fail")
	}
	// A label can turn off a global keep to discard instead.
	c.KeepVolumes = true
	if s, err := c.ForContainer("x", map[string]string{LabelDiscardVols: "true", LabelKeepVols: "false"}); err != nil || !s.DiscardVolumes {
		t.Errorf("override global keep: %+v %v", s, err)
	}
	if _, err := c.ForContainer("x", map[string]string{LabelDiscardVols: "yes please"}); err == nil {
		t.Error("bad bool should fail")
	}
	fc, err := Load([]string{"--config", writeConfig(t, "containers:\n  media:\n    discard-anonymous-volumes: true\n")}, env(nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := fc.ForContainer("media", nil); !s.DiscardVolumes {
		t.Error("file discard-anonymous-volumes not applied")
	}
	if fc, err := Load([]string{"--discard-anonymous-volumes"}, env(nil), io.Discard); err != nil || !fc.DiscardVolumes {
		t.Errorf("flag: %v", err)
	}
}
