package config

import (
	"io"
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
	if c.MinAge != 72*time.Hour || c.All || c.DryRun || c.Interval != 0 {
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
}

func TestForContainer(t *testing.T) {
	base := Config{MinAge: 72 * time.Hour}

	c, err := base.ForContainer(nil)
	if err != nil || c.Enabled {
		t.Errorf("unlabeled container should be disabled without --all: %+v %v", c, err)
	}

	all := base
	all.All = true
	if c, _ := all.ForContainer(map[string]string{LabelEnable: "false"}); c.Enabled {
		t.Error("explicit opt-out should win over --all")
	}

	c, err = base.ForContainer(map[string]string{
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
		if _, err := base.ForContainer(labels); err == nil {
			t.Errorf("ForContainer(%v) expected error", labels)
		}
	}
}
