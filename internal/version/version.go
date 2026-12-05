// Package version parses image tags that look like versions (16, 16.2-alpine,
// v1.2.3) and decides which tags are acceptable replacements for one another.
package version

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var tagRE = regexp.MustCompile(`^(v?)(\d+(?:\.\d+)*)(?:-(.+))?$`)

// Version is a tag split into its numeric parts and variant suffix.
// "v16.2-alpine3.20" has Prefix "v", Parts [16 2] and Variant "alpine3.20".
type Version struct {
	Tag     string
	Prefix  string
	Parts   []int
	Variant string
}

// Parse parses a tag. It reports false for tags with no leading version,
// such as "latest" or "stable".
func Parse(tag string) (Version, bool) {
	m := tagRE.FindStringSubmatch(tag)
	if m == nil {
		return Version{}, false
	}
	parts, ok := parseParts(m[2])
	if !ok {
		return Version{}, false
	}
	return Version{Tag: tag, Prefix: m[1], Parts: parts, Variant: m[3]}, true
}

func parseParts(s string) ([]int, bool) {
	fields := strings.Split(s, ".")
	parts := make([]int, len(fields))
	for i, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, false
		}
		parts[i] = n
	}
	return parts, true
}

// Compare compares two part lists numerically, treating missing parts as 0.
func Compare(a, b []int) int {
	for i := range max(len(a), len(b)) {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if c := cmp.Compare(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// SameFamily reports whether o uses the same prefix and variant as v, so that
// e.g. "16-alpine" is never replaced by "17-bookworm".
func (v Version) SameFamily(o Version) bool {
	return v.Prefix == o.Prefix && v.Variant == o.Variant
}

// IsParentOf reports whether o is a more specific version under v,
// e.g. "16" is the parent of "16.4" and "16.4.1".
func (v Version) IsParentOf(o Version) bool {
	return len(o.Parts) > len(v.Parts) && slices.Equal(v.Parts, o.Parts[:len(v.Parts)])
}

// SortDesc sorts versions from highest to lowest; for equal versions the more
// specific tag comes first.
func SortDesc(vs []Version) {
	slices.SortStableFunc(vs, func(a, b Version) int {
		if c := Compare(b.Parts, a.Parts); c != 0 {
			return c
		}
		return cmp.Compare(len(b.Parts), len(a.Parts))
	})
}

// Constraint is a set of comparisons a version must all satisfy, e.g.
// ">=16.2 <17". The zero value allows everything.
type Constraint struct {
	clauses []clause
	text    string
}

type clause struct {
	op    string
	parts []int
}

// ParseConstraint parses space or comma separated comparisons using the
// operators >=, >, <=, <, = (a bare version means =).
func ParseConstraint(s string) (Constraint, error) {
	fields := strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == ',' })
	if len(fields) == 0 {
		return Constraint{}, fmt.Errorf("empty constraint")
	}
	c := Constraint{text: strings.Join(fields, " ")}
	for _, f := range fields {
		op := "="
		for _, candidate := range []string{">=", "<=", "==", ">", "<", "="} {
			if strings.HasPrefix(f, candidate) {
				op = strings.Replace(candidate, "==", "=", 1)
				f = f[len(candidate):]
				break
			}
		}
		parts, ok := parseParts(strings.TrimPrefix(f, "v"))
		if !ok {
			return Constraint{}, fmt.Errorf("invalid version %q in constraint %q", f, s)
		}
		c.clauses = append(c.clauses, clause{op: op, parts: parts})
	}
	return c, nil
}

// MajorConstraint allows any version with the given major number.
func MajorConstraint(major int) Constraint {
	return Constraint{
		clauses: []clause{{">=", []int{major}}, {"<", []int{major + 1}}},
		text:    fmt.Sprintf(">=%d <%d", major, major+1),
	}
}

// Allows reports whether parts satisfies every comparison.
func (c Constraint) Allows(parts []int) bool {
	for _, cl := range c.clauses {
		r := Compare(parts, cl.parts)
		var ok bool
		switch cl.op {
		case ">=":
			ok = r >= 0
		case ">":
			ok = r > 0
		case "<=":
			ok = r <= 0
		case "<":
			ok = r < 0
		default:
			ok = r == 0
		}
		if !ok {
			return false
		}
	}
	return true
}

func (c Constraint) String() string { return c.text }
