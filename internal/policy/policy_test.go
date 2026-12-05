package policy

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/matthew-jones-uk/duller/internal/version"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func daysAgo(d float64) time.Time { return now.Add(-time.Duration(d * 24 * float64(time.Hour))) }

// fakeRegistry maps tag -> digest and digest -> created.
type fakeRegistry struct {
	tags    map[string]string
	created map[string]time.Time
}

func (f fakeRegistry) Tags(_ context.Context, _ string) ([]string, error) {
	var out []string
	for t := range f.tags {
		out = append(out, t)
	}
	return out, nil
}

func (f fakeRegistry) Digest(_ context.Context, ref string) (string, error) {
	tag := ref[strings.LastIndex(ref, ":")+1:]
	d, ok := f.tags[tag]
	if !ok {
		return "", fmt.Errorf("no tag %s", tag)
	}
	return d, nil
}

func (f fakeRegistry) Created(_ context.Context, ref string) (time.Time, error) {
	return f.created[ref[strings.Index(ref, "@")+1:]], nil
}

func TestDecide(t *testing.T) {
	// postgres-like repo: 16.4 / 16.4.1 / 16 are a fresh build, 16.3 is old.
	pg := fakeRegistry{
		tags: map[string]string{
			"16": "d164", "16.4": "d164", "16.4.1": "d164",
			"16.3": "d163", "16.3.2": "d163",
			"16.2": "d162",
			"17":   "d17", "17.1": "d17",
			"16-alpine": "a164", "16.3-alpine": "a163",
			"latest": "d17",
		},
		created: map[string]time.Time{
			"d164": daysAgo(1), "d163": daysAgo(20), "d162": daysAgo(60),
			"d17": daysAgo(30), "a164": daysAgo(1), "a163": daysAgo(20),
		},
	}
	mustConstraint := func(s string) *version.Constraint {
		c, err := version.ParseConstraint(s)
		if err != nil {
			t.Fatal(err)
		}
		return &c
	}

	tests := []struct {
		name       string
		reg        fakeRegistry
		cur        Current
		minAge     time.Duration
		constraint *version.Constraint
		action     Action
		digest     string
		reference  string
	}{
		{
			name:      "floating major falls back to older release",
			reg:       pg,
			cur:       Current{Repo: "postgres", Tag: "16", Digests: []string{"d162"}, Created: daysAgo(60)},
			minAge:    3 * 24 * time.Hour,
			action:    Update,
			digest:    "d163",
			reference: "postgres:16",
		},
		{
			name:      "floating major takes current build once old enough",
			reg:       pg,
			cur:       Current{Repo: "postgres", Tag: "16", Digests: []string{"d162"}, Created: daysAgo(60)},
			minAge:    12 * time.Hour,
			action:    Update,
			digest:    "d164",
			reference: "postgres:16",
		},
		{
			name:   "floating major never moves to next major",
			reg:    pg,
			cur:    Current{Repo: "postgres", Tag: "16", Digests: []string{"d163"}, Created: daysAgo(20)},
			minAge: 3 * 24 * time.Hour,
			action: Deferred,
		},
		{
			name:      "fixed minor moves to newest old-enough minor and retags",
			reg:       pg,
			cur:       Current{Repo: "postgres", Tag: "16.2", Digests: []string{"d162"}, Created: daysAgo(60)},
			minAge:    3 * 24 * time.Hour,
			action:    Update,
			digest:    "d163",
			reference: "postgres:16.3",
		},
		{
			name:   "variant is kept",
			reg:    pg,
			cur:    Current{Repo: "postgres", Tag: "16-alpine", Digests: []string{"a163"}, Created: daysAgo(20)},
			minAge: 3 * 24 * time.Hour,
			action: Deferred,
		},
		{
			name:       "constraint override allows next major",
			reg:        pg,
			cur:        Current{Repo: "postgres", Tag: "16.3", Digests: []string{"d163"}, Created: daysAgo(20)},
			minAge:     3 * 24 * time.Hour,
			constraint: mustConstraint(">=16 <18"),
			action:     Update,
			digest:     "d17",
			reference:  "postgres:17.1",
		},
		{
			name:   "already up to date",
			reg:    pg,
			cur:    Current{Repo: "postgres", Tag: "16", Digests: []string{"d164"}, Created: daysAgo(1)},
			minAge: 3 * 24 * time.Hour,
			action: UpToDate,
		},
		{
			name: "latest deferred while too new",
			reg: fakeRegistry{
				tags:    map[string]string{"latest": "new"},
				created: map[string]time.Time{"new": daysAgo(1)},
			},
			cur:    Current{Repo: "nginx", Tag: "latest", Digests: []string{"old"}, Created: daysAgo(10)},
			minAge: 3 * 24 * time.Hour,
			action: Deferred,
		},
		{
			name:      "latest updated once old enough",
			reg:       pg,
			cur:       Current{Repo: "postgres", Tag: "latest", Digests: []string{"old"}, Created: daysAgo(40)},
			minAge:    3 * 24 * time.Hour,
			action:    Update,
			digest:    "d17",
			reference: "postgres:latest",
		},
		{
			name: "unknown build time is never deployed",
			reg: fakeRegistry{
				tags:    map[string]string{"latest": "new"},
				created: map[string]time.Time{},
			},
			cur:    Current{Repo: "nginx", Tag: "latest", Digests: []string{"old"}},
			minAge: time.Hour,
			action: Deferred,
		},
		{
			name: "no min age: unknown build time is fine",
			reg: fakeRegistry{
				tags:    map[string]string{"latest": "new"},
				created: map[string]time.Time{},
			},
			cur:       Current{Repo: "nginx", Tag: "latest", Digests: []string{"old"}, Created: daysAgo(10)},
			minAge:    0,
			action:    Update,
			digest:    "new",
			reference: "nginx:latest",
		},
		{
			name:      "no min age: brand new image is taken",
			reg:       pg,
			cur:       Current{Repo: "postgres", Tag: "16", Digests: []string{"d163"}, Created: daysAgo(20)},
			minAge:    0,
			action:    Update,
			digest:    "d164",
			reference: "postgres:16",
		},
		{
			name: "never moves to an image older than the running one",
			reg: fakeRegistry{
				tags:    map[string]string{"latest": "older"},
				created: map[string]time.Time{"older": daysAgo(30)},
			},
			cur:    Current{Repo: "nginx", Tag: "latest", Digests: []string{"local"}, Created: daysAgo(10)},
			minAge: time.Hour,
			action: UpToDate,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := Decide(context.Background(), tt.reg, tt.cur, Options{
				MinAge:     tt.minAge,
				Constraint: tt.constraint,
				Now:        func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			if d.Action != tt.action {
				t.Fatalf("action = %s (%s), want %s", d.Action, d.Reason, tt.action)
			}
			if tt.action != Update {
				return
			}
			if d.Digest != tt.digest || d.Reference != tt.reference {
				t.Errorf("got digest %s reference %s, want %s %s", d.Digest, d.Reference, tt.digest, tt.reference)
			}
		})
	}
}

func TestDecideUnversionedFallback(t *testing.T) {
	reg := fakeRegistry{
		tags: map[string]string{
			"stable": "d1", "latest": "d1", "2026.12.1": "d1",
			"2026.12.0":   "d0",
			"2026.11.3":   "n3",
			"2026.11.2":   "n2",
			"2026.12.2b1": "beta", // not a version: ignored
			"dev":         "dev",
		},
		created: map[string]time.Time{
			"d1": daysAgo(2), "d0": daysAgo(5), "n3": daysAgo(20), "n2": daysAgo(30),
			"beta": daysAgo(10), "dev": daysAgo(0.1),
		},
	}
	opts := func(minAge time.Duration) Options {
		return Options{MinAge: minAge, Now: func() time.Time { return now }}
	}

	d, err := Decide(context.Background(), reg, Current{Repo: "app", Tag: "stable", Digests: []string{"n3"}, Created: daysAgo(20)}, opts(3*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != Update || d.Digest != "d0" || d.Tag != "2026.12.0" || d.Reference != "app:stable" {
		t.Fatalf("got %+v, want update to 2026.12.0 keeping app:stable", d)
	}
	if !strings.Contains(d.Fallback, "stable is 2026.12.1") {
		t.Errorf("Fallback = %q", d.Fallback)
	}

	// Everything newer than the running image is too new: deferred.
	d, err = Decide(context.Background(), reg, Current{Repo: "app", Tag: "stable", Digests: []string{"n3"}, Created: daysAgo(20)}, opts(7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != Deferred || d.Fallback == "" {
		t.Fatalf("got %+v, want deferred with fallback note", d)
	}

	// No version tag shares dev's digest: deferred, and the note says so.
	d, err = Decide(context.Background(), reg, Current{Repo: "app", Tag: "dev", Digests: []string{"old"}, Created: daysAgo(40)}, opts(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != Deferred || !strings.Contains(d.Fallback, "no version tag matches") {
		t.Fatalf("got %+v, want deferred with no-match note", d)
	}
}
