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
	if d.Action != Deferred || !strings.Contains(d.Fallback, "none of the version tags checked matches") {
		t.Fatalf("got %+v, want deferred with no-match note", d)
	}
}

func TestDecideLinuxServer(t *testing.T) {
	// Modeled on a real linuxserver image: latest = newest stable ls build, plus a
	// develop line, version-/arch copies and junk bare-number tags.
	reg := fakeRegistry{
		tags: map[string]string{
			"latest":                   "s300",
			"4.0.16.2944-ls300":        "s300",
			"version-4.0.16.2944":      "s300",
			"amd64-4.0.16.2944-ls300":  "a300",
			"4.0.16.2944-ls299":        "s299",
			"4.0.15.2941-ls298":        "s298",
			"4.0.14.2939-ls290":        "s290",
			"develop-5.0.0.3041-ls213": "dev",
			"develop-5.0.0.3040-ls212": "dev2",
			"176":                      "junk1",
			"175":                      "junk2",
			"174":                      "junk3",
		},
		created: map[string]time.Time{
			"s300": daysAgo(1), "s299": daysAgo(6), "s298": daysAgo(16), "s290": daysAgo(40),
			"dev": daysAgo(0.5), "dev2": daysAgo(20), "a300": daysAgo(1),
			"junk1": daysAgo(400), "junk2": daysAgo(401), "junk3": daysAgo(402),
		},
	}
	opts := Options{MinAge: 14 * 24 * time.Hour, Now: func() time.Time { return now }}

	d, err := Decide(context.Background(), reg, Current{Repo: "linuxserver/someapp", Tag: "latest", Digests: []string{"s290"}, Created: daysAgo(40)}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != Update || d.Digest != "s298" || d.Reference != "linuxserver/someapp:latest" {
		t.Fatalf("got %+v, want update to 4.0.15.2941-ls298 keeping :latest", d)
	}
	if !strings.Contains(d.Fallback, "latest is 4.0.16.2944-ls300 (linuxserver scheme)") {
		t.Errorf("Fallback = %q", d.Fallback)
	}

	// A pinned ls tag moves to the newest old-enough build of the same line,
	// never to develop.
	d, err = Decide(context.Background(), reg, Current{Repo: "linuxserver/someapp", Tag: "4.0.14.2939-ls290", Digests: []string{"s290"}, Created: daysAgo(40)}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != Update || d.Tag != "4.0.15.2941-ls298" || d.Reference != "linuxserver/someapp:4.0.15.2941-ls298" {
		t.Fatalf("pinned: got %+v, want retag to 4.0.15.2941-ls298", d)
	}

	// Forcing the default scheme can't read ls builds as one line: no fallback.
	forced := opts
	forced.Scheme = "default"
	d, err = Decide(context.Background(), reg, Current{Repo: "linuxserver/someapp", Tag: "latest", Digests: []string{"s290"}, Created: daysAgo(40)}, forced)
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != Deferred {
		t.Fatalf("forced default: got %+v, want deferred", d)
	}
}

func TestDecideNoVersionTags(t *testing.T) {
	reg := fakeRegistry{
		tags:    map[string]string{"latest": "new", "nightly-9790c25": "n1", "nightly-1.6.3-beta.9": "n2"},
		created: map[string]time.Time{"new": daysAgo(1)},
	}
	d, err := Decide(context.Background(), reg, Current{Repo: "ghcr.io/hotio/otherapp", Tag: "latest", Digests: []string{"old"}, Created: daysAgo(30)},
		Options{MinAge: 14 * 24 * time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if d.Action != Deferred || d.Fallback != "no version tags in this repository, so older releases cannot be found" {
		t.Fatalf("got %+v", d)
	}
}

func TestDecideBuildCounterReset(t *testing.T) {
	// A real linuxserver image: the build counter restarted, so latest is ls7 while
	// older builds of the same version are ls325-ls329.
	tags := map[string]string{"latest": "new"}
	created := map[string]time.Time{"new": daysAgo(2)}
	for b := 325; b <= 329; b++ {
		tag := fmt.Sprintf("4.0.20.3014-ls%d", b)
		tags[tag], created[tag] = tag, daysAgo(float64(400-b))
	}
	for b := 1; b <= 7; b++ {
		tag := fmt.Sprintf("4.0.20.3014-ls%d", b)
		tags[tag], created[tag] = tag, daysAgo(float64(30-3*b))
	}
	tags["4.0.20.3014-ls7"] = "new"
	reg := fakeRegistry{tags: tags, created: created}

	d, err := Decide(context.Background(), reg, Current{Repo: "linuxserver/someapp", Tag: "latest", Digests: []string{"old"}, Created: daysAgo(60)},
		Options{MinAge: 14 * 24 * time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(d.Fallback, "latest is 4.0.20.3014-ls7") {
		t.Fatalf("Fallback = %q", d.Fallback)
	}
	// ls6 is 12 days old, ls5 15 days: ls5 is the newest old-enough build.
	if d.Action != Update || d.Tag != "4.0.20.3014-ls5" {
		t.Fatalf("got %+v, want update to 4.0.20.3014-ls5", d)
	}
}
