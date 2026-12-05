package version

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Tag is an image tag read by a Scheme.
type Tag struct {
	Name   string // the tag itself
	Scheme string // the scheme that read it
	// Line is the release stream, for logs: "develop", "nightly", a variant
	// such as "alpine", or "" for the main one.
	Line string
	// Family groups tags that can stand in for one another: same scheme,
	// line and naming style. A container never moves to another family.
	Family string
	Parts  []int
	Build  int // publisher's rebuild counter (linuxserver's -lsN); 0 if none
}

// Group is the family plus the number of version parts: tags in one group
// are releases of the same thing at the same precision (16.2.1 and 16.4.0,
// but not 16 or 16.4).
func (t Tag) Group() string { return t.Family + "/" + strconv.Itoa(len(t.Parts)) }

// IsParentOf reports whether o is a more specific version under t in the same
// family, e.g. "16" is the parent of "16.4" and "16.4.1".
func (t Tag) IsParentOf(o Tag) bool {
	return t.Family == o.Family && len(o.Parts) > len(t.Parts) && slices.Equal(t.Parts, o.Parts[:len(t.Parts)])
}

// CompareTags orders tags by version, then build.
func CompareTags(a, b Tag) int {
	if c := Compare(a.Parts, b.Parts); c != 0 {
		return c
	}
	return cmp.Compare(a.Build, b.Build)
}

// SortTagsDesc sorts tags newest first; for equal versions the more specific
// tag comes first.
func SortTagsDesc(ts []Tag) {
	slices.SortStableFunc(ts, func(a, b Tag) int {
		if c := CompareTags(b, a); c != 0 {
			return c
		}
		return cmp.Compare(len(b.Parts), len(a.Parts))
	})
}

// Scheme reads one publisher's tag naming.
type Scheme struct {
	Name  string
	hints []string // repository name fragments that suggest this scheme
	parse func(tag string) (Tag, bool)
}

// Parse reads tag, reporting false if it isn't in this scheme's format.
func (s *Scheme) Parse(tag string) (Tag, bool) {
	t, ok := s.parse(tag)
	if !ok {
		return Tag{}, false
	}
	t.Name, t.Scheme = tag, s.Name
	t.Family = s.Name + "|" + t.Family
	return t, true
}

// Hinted reports whether the repository name suggests this scheme.
func (s *Scheme) Hinted(repo string) bool {
	for _, h := range s.hints {
		if strings.Contains(repo, h) {
			return true
		}
	}
	return false
}

var (
	// linuxserver.io: 4.0.9.2244-ls257, v4.0.0-ls239, 4.1.4-r0-ls372 (Alpine
	// package revision), develop-5.0.0.3041-ls213 (other release lines as a
	// word prefix). Their version-… and per-architecture copies have no -ls
	// suffix and are ignored.
	linuxserverRE = regexp.MustCompile(`^(?:([a-z][a-z0-9]*)-)?(v?)(\d+(?:\.\d+)*)(?:-r(\d+))?-ls(\d+)$`)
	// hotio: release-1.6.2, nightly-1.6.3 (release line as a word prefix).
	hotioRE = regexp.MustCompile(`^([a-z]+)-(\d+(?:\.\d+)*)$`)
	// Per-architecture copies (amd64-4.0.9.2244-ls257) are single-platform
	// images that never match a multi-platform tag.
	archPrefixRE = regexp.MustCompile(`^(amd64|arm64v8|arm32v[5-7]|arm64|armhf|i386|ppc64le|s390x|riscv64)$`)
)

// LinuxServer reads linuxserver.io tags.
var LinuxServer = &Scheme{
	Name:  "linuxserver",
	hints: []string{"linuxserver/"},
	parse: func(tag string) (Tag, bool) {
		m := linuxserverRE.FindStringSubmatch(tag)
		if m == nil || archPrefixRE.MatchString(m[1]) {
			return Tag{}, false
		}
		parts, ok := parseParts(m[3])
		build, err := strconv.Atoi(m[5])
		if !ok || err != nil {
			return Tag{}, false
		}
		style := m[2]
		if m[4] != "" {
			style += "-r"
		}
		return Tag{Line: m[1], Family: m[1] + "|" + style, Parts: parts, Build: build}, true
	},
}

// Hotio reads hotio tags.
var Hotio = &Scheme{
	Name:  "hotio",
	hints: []string{"hotio/"},
	parse: func(tag string) (Tag, bool) {
		m := hotioRE.FindStringSubmatch(tag)
		if m == nil {
			return Tag{}, false
		}
		parts, ok := parseParts(m[2])
		if !ok {
			return Tag{}, false
		}
		return Tag{Line: m[1], Family: m[1], Parts: parts}, true
	},
}

// Default reads common version tags: 16, 16.2-alpine, v1.2.3, 2026.12.0.
// A suffix after "-" is a variant, kept as its own line.
var Default = &Scheme{
	Name: "default",
	parse: func(tag string) (Tag, bool) {
		v, ok := Parse(tag)
		if !ok {
			return Tag{}, false
		}
		return Tag{Line: v.Variant, Family: v.Prefix + "|" + v.Variant, Parts: v.Parts}, true
	},
}

// Schemes are the known tag formats, most specific first.
var Schemes = []*Scheme{LinuxServer, Hotio, Default}

// SchemeByName finds a scheme by name.
func SchemeByName(name string) (*Scheme, bool) {
	for _, s := range Schemes {
		if s.Name == name {
			return s, true
		}
	}
	return nil, false
}

// SchemeNames lists the known scheme names.
func SchemeNames() []string {
	var out []string
	for _, s := range Schemes {
		out = append(out, s.Name)
	}
	return out
}

// SchemesFor returns the schemes to try for repo: only the forced one if
// force names a scheme, otherwise schemes hinted by the repository name
// first, then the other specific schemes, then Default.
func SchemesFor(repo, force string) []*Scheme {
	if s, ok := SchemeByName(force); ok {
		return []*Scheme{s}
	}
	var hinted, rest []*Scheme
	for _, s := range Schemes {
		if s.Hinted(repo) {
			hinted = append(hinted, s)
		} else {
			rest = append(rest, s)
		}
	}
	return append(hinted, rest...)
}
