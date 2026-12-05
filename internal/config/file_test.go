package config

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const sample = `
# comments are fine
min-age: 3d
all: true
interval: 6h
keep-anonymous-volumes: false
log-level: debug

metrics:
  addr: ":9090"
  file: /tmp/duller.prom

telegram:
  chat-id: 123456789
  token: "123:abc"
  dry-run: true

containers:
  myapp:
    min-age: 7d
  postgres:
    constraint: ">=16 <18"
    keep-anonymous-volumes: true
  legacy:
    enable: false
`

func TestConfigFile(t *testing.T) {
	path := writeConfig(t, sample)
	c, err := Load([]string{"--config", path}, env(nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.MinAge != 72*time.Hour || !c.All || c.Interval != 6*time.Hour || c.LogLevel != "debug" {
		t.Errorf("globals = %+v", c)
	}
	if c.MetricsAddr != ":9090" || c.MetricsFile != "/tmp/duller.prom" {
		t.Errorf("metrics = %q %q", c.MetricsAddr, c.MetricsFile)
	}
	if c.TelegramChatID != "123456789" || c.TelegramToken != "123:abc" || !c.TelegramDryRun {
		t.Errorf("telegram = %q %q %v", c.TelegramChatID, c.TelegramToken, c.TelegramDryRun)
	}

	app, err := c.ForContainer("myapp", nil)
	if err != nil || app.MinAge != 7*24*time.Hour || !app.Enabled {
		t.Errorf("myapp = %+v %v", app, err)
	}
	// Labels win over the file.
	app, _ = c.ForContainer("myapp", map[string]string{LabelMinAge: "1d"})
	if app.MinAge != 24*time.Hour {
		t.Errorf("label should override file: MinAge = %s", app.MinAge)
	}
	pg, _ := c.ForContainer("postgres", nil)
	if pg.Constraint == nil || !pg.Constraint.Allows([]int{17}) || !pg.KeepVolumes || pg.MinAge != 72*time.Hour {
		t.Errorf("postgres = %+v", pg)
	}
	if legacy, _ := c.ForContainer("legacy", nil); legacy.Enabled {
		t.Error("legacy should be opted out by the file despite all: true")
	}
	if other, _ := c.ForContainer("other", nil); other.MinAge != 72*time.Hour || !other.Enabled {
		t.Errorf("other = %+v", other)
	}
}

func TestConfigFilePrecedence(t *testing.T) {
	path := writeConfig(t, "min-age: 3d\ninterval: 6h\ntelegram:\n  chat-id: 1\n  token: file-token\n")

	// Environment beats the file; flags beat both. DULLER_CONFIG finds the file.
	c, err := Load([]string{"--min-age=12h"}, env(map[string]string{
		"DULLER_CONFIG":         path,
		"DULLER_MIN_AGE":        "1d",
		"DULLER_INTERVAL":       "1h",
		"DULLER_TELEGRAM_TOKEN": "env-token",
	}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.MinAge != 12*time.Hour || c.Interval != time.Hour || c.TelegramToken != "env-token" || c.ConfigFile != path {
		t.Errorf("precedence wrong: %+v", c)
	}

	// --config=path form.
	if c, err := Load([]string{"-config=" + path}, env(nil), io.Discard); err != nil || c.MinAge != 72*time.Hour {
		t.Errorf("-config=path: %+v %v", c, err)
	}
}

func TestConfigFileJSON(t *testing.T) {
	path := writeConfig(t, `{"min-age": "2d", "containers": {"web": {"enable": true}}}`)
	c, err := Load([]string{"--config", path}, env(nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if web, _ := c.ForContainer("web", nil); c.MinAge != 48*time.Hour || !web.Enabled {
		t.Errorf("json config = %+v / %+v", c, web)
	}
}

func TestConfigFileErrors(t *testing.T) {
	tests := map[string]string{
		"unknown key":              "min_age: 3d\n",
		"unknown nested key":       "telegram:\n  chatid: 1\n",
		"unknown container key":    "containers:\n  web:\n    minage: 1d\n",
		"bad duration":             "min-age: soon\n",
		"bad bool":                 "all: maybe\n",
		"list instead of value":    "min-age: [1, 2]\n",
		"bad container constraint": "containers:\n  web:\n    constraint: \"~1\"\n",
		"not yaml":                 "min-age: [\n",
	}
	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Load([]string{"--config", writeConfig(t, content)}, env(nil), io.Discard); err == nil {
				t.Errorf("expected error for %q", content)
			}
		})
	}

	_, err := Load([]string{"--config", writeConfig(t, "\nmin_age: 3d\n")}, env(nil), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "min_age") {
		t.Errorf("unknown key error should name the key and line: %v", err)
	}
	if _, err := Load([]string{"--config", "/does/not/exist.yaml"}, env(nil), io.Discard); err == nil {
		t.Error("missing config file should fail")
	}
	if _, err := Load([]string{"--config"}, env(nil), io.Discard); err == nil {
		t.Error("--config without a value should fail")
	}

	// An empty file is fine.
	if _, err := Load([]string{"--config", writeConfig(t, "")}, env(nil), io.Discard); err != nil {
		t.Errorf("empty file: %v", err)
	}
}

func TestConfigFileRollback(t *testing.T) {
	path := writeConfig(t, "rollback: false\ncontainers:\n  db:\n    rollback: true\n")
	c, err := Load([]string{"--config", path}, env(nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.Rollback {
		t.Error("rollback: false in the file not applied")
	}
	if db, _ := c.ForContainer("db", nil); !db.Rollback {
		t.Error("containers.db.rollback: true not applied")
	}
	if web, _ := c.ForContainer("web", nil); web.Rollback {
		t.Error("web should inherit rollback: false")
	}
}
