package version

import (
	"slices"
	"testing"
)

func TestSchemeParse(t *testing.T) {
	tests := []struct {
		scheme *Scheme
		tag    string
		ok     bool
		line   string
		parts  []int
		build  int
	}{
		// linuxserver, from real tags
		{LinuxServer, "4.0.9.2244-ls257", true, "", []int{4, 0, 9, 2244}, 257},
		{LinuxServer, "v4.0.0-ls239", true, "", []int{4, 0, 0}, 239},
		{LinuxServer, "4.1.4-r0-ls372", true, "", []int{4, 1, 4}, 372},
		{LinuxServer, "1.0.20260223-r0-ls132", true, "", []int{1, 0, 20260223}, 132},
		{LinuxServer, "develop-5.0.0.3041-ls213", true, "develop", []int{5, 0, 0, 3041}, 213},
		{LinuxServer, "nightly-7.1.1.11003-ls39", true, "nightly", []int{7, 1, 1, 11003}, 39},
		{LinuxServer, "v4-4.0.0.247-ls43", true, "v4", []int{4, 0, 0, 247}, 43},
		{LinuxServer, "legacy-v1.0.20210914-ls80", true, "legacy", []int{1, 0, 20210914}, 80},
		{LinuxServer, "version-4.0.9.2244", false, "", nil, 0},
		{LinuxServer, "amd64-4.0.9.2244-ls257", false, "", nil, 0}, // single-architecture copy
		{LinuxServer, "arm64v8-develop-5.0.0.3041-ls213", false, "", nil, 0},
		{LinuxServer, "176", false, "", nil, 0},
		{LinuxServer, "latest", false, "", nil, 0},
		// hotio
		{Hotio, "release-1.6.2", true, "release", []int{1, 6, 2}, 0},
		{Hotio, "nightly-1.6.3", true, "nightly", []int{1, 6, 3}, 0},
		{Hotio, "nightly-1.6.3-beta.9", false, "", nil, 0},
		{Hotio, "nightly-9790c25", false, "", nil, 0},
		{Hotio, "1.6.2", false, "", nil, 0},
		// default
		{Default, "16.2-alpine", true, "alpine", []int{16, 2}, 0},
		{Default, "2026.12.0", true, "", []int{2026, 12, 0}, 0},
		{Default, "v1.2.3", true, "", []int{1, 2, 3}, 0},
		{Default, "latest", false, "", nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.scheme.Name+"/"+tt.tag, func(t *testing.T) {
			got, ok := tt.scheme.Parse(tt.tag)
			if ok != tt.ok {
				t.Fatalf("ok = %v, want %v", ok, tt.ok)
			}
			if !ok {
				return
			}
			if got.Name != tt.tag || got.Scheme != tt.scheme.Name || got.Line != tt.line || !slices.Equal(got.Parts, tt.parts) || got.Build != tt.build {
				t.Errorf("got %+v", got)
			}
		})
	}
}

func TestSchemeFamilies(t *testing.T) {
	parse := func(s *Scheme, tag string) Tag {
		t.Helper()
		v, ok := s.Parse(tag)
		if !ok {
			t.Fatalf("%s did not parse %q", s.Name, tag)
		}
		return v
	}
	// Builds of the same release line group together and order by build.
	a, b := parse(LinuxServer, "3.1.0.5799-ls171"), parse(LinuxServer, "3.1.0.5799-ls170")
	c := parse(LinuxServer, "3.0.2.5780-ls169")
	if a.Group() != b.Group() || a.Group() != c.Group() {
		t.Error("ls builds should share a group")
	}
	if CompareTags(a, b) <= 0 || CompareTags(b, c) <= 0 {
		t.Error("ordering should be version, then build")
	}
	// Release lines and naming styles stay apart.
	for _, other := range []string{"develop-3.1.0.5799-ls171", "v3.1.0.5799-ls171", "3.1.0.5799-r0-ls171"} {
		if parse(LinuxServer, other).Group() == a.Group() {
			t.Errorf("%s should not share a group with %s", other, a.Name)
		}
	}
	// Default keeps variants and precision apart.
	if parse(Default, "16-alpine").Group() == parse(Default, "16").Group() ||
		parse(Default, "16.2").Group() == parse(Default, "16.2.1").Group() {
		t.Error("default groups should split by variant and precision")
	}
	if !parse(Default, "16").IsParentOf(parse(Default, "16.4.1")) || parse(Default, "16").IsParentOf(parse(Default, "17.0")) {
		t.Error("IsParentOf wrong")
	}

	ts := []Tag{parse(Default, "16.2"), parse(Default, "16.10"), parse(Default, "16.2.1"), parse(Default, "16")}
	SortTagsDesc(ts)
	var names []string
	for _, v := range ts {
		names = append(names, v.Name)
	}
	if want := []string{"16.10", "16.2.1", "16.2", "16"}; !slices.Equal(names, want) {
		t.Errorf("SortTagsDesc = %v, want %v", names, want)
	}
}

func TestSchemesFor(t *testing.T) {
	names := func(ss []*Scheme) []string {
		var out []string
		for _, s := range ss {
			out = append(out, s.Name)
		}
		return out
	}
	tests := map[string][]string{
		"linuxserver/someapp":         {"linuxserver", "hotio", "default"},
		"lscr.io/linuxserver/someapp": {"linuxserver", "hotio", "default"},
		"ghcr.io/hotio/otherapp":      {"hotio", "linuxserver", "default"},
		"ghcr.io/example/app":         {"linuxserver", "hotio", "default"},
	}
	for repo, want := range tests {
		if got := names(SchemesFor(repo, "")); !slices.Equal(got, want) {
			t.Errorf("SchemesFor(%s) = %v, want %v", repo, got, want)
		}
	}
	if got := names(SchemesFor("linuxserver/someapp", "default")); !slices.Equal(got, []string{"default"}) {
		t.Errorf("forced scheme = %v", got)
	}
}
