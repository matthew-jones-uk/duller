// Package policy decides which image a container should move to, given the
// image it runs, the tags in its repository and a minimum image age.
package policy

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/matthew-jones-uk/duller/internal/version"
)

// Registry is the subset of registry access the policy needs.
type Registry interface {
	// Tags lists the tags of repo (an image reference without tag or digest).
	Tags(ctx context.Context, repo string) ([]string, error)
	// Digest resolves ref (repo:tag) to its top-level manifest digest.
	Digest(ctx context.Context, ref string) (string, error)
	// Created returns when the image at ref (repo@digest) was built, for the
	// platform in use. It returns the zero time if the age is unknown.
	Created(ctx context.Context, ref string) (time.Time, error)
}

// Current describes the image a container is running.
type Current struct {
	Repo    string    // image reference without tag, as written in the container config
	Tag     string    // tag from the container config ("latest" if none)
	Digests []string  // repo digests of the running image ("sha256:...")
	Created time.Time // build time of the running image; zero if unknown
}

// Options tune a decision.
type Options struct {
	MinAge time.Duration
	// Constraint overrides the default scope (same major version) for
	// version-like tags. Nil means the default.
	Constraint *version.Constraint
	// Scheme forces a tag scheme by name (see version.Schemes); "" picks
	// automatically.
	Scheme string
	Now    func() time.Time
}

// Action is the outcome of a decision.
type Action int

const (
	UpToDate Action = iota // nothing newer is available
	Update                 // move to the target image
	Deferred               // newer images exist but are younger than the minimum age
)

func (a Action) String() string {
	switch a {
	case Update:
		return "update"
	case Deferred:
		return "deferred"
	default:
		return "up-to-date"
	}
}

// Decision is the result of Decide.
type Decision struct {
	Action Action
	Reason string
	// Set when Action is Update:
	Tag       string    // tag the target image was found under
	Digest    string    // top-level manifest digest to pull
	Created   time.Time // build time of the target image
	Reference string    // image reference (repo:tag) for the recreated container

	// Fallback describes the version-tag fallback for a tag without a
	// version (e.g. "stable is 2026.12.1"), when one was attempted.
	Fallback string
}

// Limits on registry lookups for the version-tag fallback.
const (
	maxAnchorProbes = 30 // version tags checked, in all, to find which one a floating tag is
	headsPerGroup   = 3  // newest tags checked per release line…
	// …plus every build of the line's newest version, up to this many, since
	// build counters can restart (one linuxserver image's latest was
	// 4.0.20.3014-ls7 while older builds of it were numbered ls325-ls329).
	maxNewestBuilds = 15
	maxFallbacks    = 30 // older version tags considered after that
)

type candidate struct {
	tag   string
	retag bool // the container's reference moves to this tag
	// expand marks a tag without a version: if its image is too new, older
	// releases are looked up through the version tags (see fallback).
	expand bool
}

// Decide picks the newest acceptable image for cur.
//
// Candidates are checked newest first:
//  1. higher versions with the same shape and variant (16.2.1 -> 16.2.3), in scope;
//  2. the running tag itself, which may have been rebuilt;
//  3. more specific tags under the running tag (16 -> 16.4.1), so a floating
//     tag whose latest build is too new can fall back to an older release.
//
// A tag without a version (stable, latest) whose image is too new is matched
// to the version tag sharing its digest (stable = 2026.12.1), and lower
// versions of that shape become candidates, keeping the running tag.
//
// The first candidate that is at least MinAge old wins. Reaching the running
// image ends the search, as does (for candidates that keep the running tag) an
// image built no later than the running one.
func Decide(ctx context.Context, reg Registry, cur Current, opts Options) (Decision, error) {
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}

	cands, err := candidates(ctx, reg, cur, opts)
	if err != nil {
		return Decision{}, err
	}

	var tooNew []string
	var fallbackNote string
	checked := map[string]bool{} // digests already found too new
	finish := func() Decision {
		if len(tooNew) == 0 {
			return Decision{Action: UpToDate, Reason: "running the newest eligible image", Fallback: fallbackNote}
		}
		shown := tooNew[:min(len(tooNew), 3)]
		more := ""
		if len(tooNew) > len(shown) {
			more = fmt.Sprintf(" and %d more", len(tooNew)-len(shown))
		}
		return Decision{
			Action:   Deferred,
			Reason:   fmt.Sprintf("newer images are younger than %s: %s%s", opts.MinAge, strings.Join(shown, ", "), more),
			Fallback: fallbackNote,
		}
	}

	for i := 0; i < len(cands); i++ {
		c := cands[i]
		ref := cur.Repo + ":" + c.tag
		digest, err := reg.Digest(ctx, ref)
		if err != nil {
			return Decision{}, fmt.Errorf("resolve %s: %w", ref, err)
		}
		if slices.Contains(cur.Digests, digest) {
			return finish(), nil
		}
		if checked[digest] {
			continue
		}
		checked[digest] = true
		created, err := reg.Created(ctx, cur.Repo+"@"+digest)
		if err != nil {
			return Decision{}, fmt.Errorf("read build time of %s: %w", ref, err)
		}
		// With a minimum age, an image whose build time is unknown cannot be
		// shown to be old enough. Without one, it is eligible as it is.
		if created.IsZero() && opts.MinAge > 0 {
			tooNew = append(tooNew, c.tag+" (build time unknown)")
			if c.expand {
				more, note, err := fallback(ctx, reg, cur, opts, digest)
				if err != nil {
					return Decision{}, err
				}
				cands, fallbackNote = append(cands, more...), note
			}
			continue
		}
		// A higher version tag is an upgrade even if it was built earlier
		// (e.g. a backported patch release). For the running tag and its more
		// specific tags, an image no newer than the running one ends the search.
		if !c.retag && !created.IsZero() && !cur.Created.IsZero() && !created.After(cur.Created) {
			return finish(), nil
		}
		age := now().Sub(created)
		if created.IsZero() {
			age = 0
		}
		if age < opts.MinAge {
			tooNew = append(tooNew, fmt.Sprintf("%s (%s old)", c.tag, age.Round(time.Minute)))
			if c.expand {
				more, note, err := fallback(ctx, reg, cur, opts, digest)
				if err != nil {
					return Decision{}, err
				}
				cands, fallbackNote = append(cands, more...), note
			}
			continue
		}
		refTag := cur.Tag
		if c.retag {
			refTag = c.tag
		}
		return Decision{
			Action:    Update,
			Reason:    built(c.tag, created, age),
			Tag:       c.tag,
			Digest:    digest,
			Created:   created,
			Reference: cur.Repo + ":" + refTag,
			Fallback:  fallbackNote,
		}, nil
	}
	return finish(), nil
}

func candidates(ctx context.Context, reg Registry, cur Current, opts Options) ([]candidate, error) {
	own := candidate{tag: cur.Tag}
	var scheme *version.Scheme
	var v version.Tag
	for _, sch := range version.SchemesFor(cur.Repo, opts.Scheme) {
		if t, ok := sch.Parse(cur.Tag); ok {
			scheme, v = sch, t
			break
		}
	}
	if scheme == nil {
		own.expand = true
		return []candidate{own}, nil
	}
	scope := version.MajorConstraint(v.Parts[0])
	if opts.Constraint != nil {
		scope = *opts.Constraint
	}

	tags, err := reg.Tags(ctx, cur.Repo)
	if err != nil {
		return nil, fmt.Errorf("list tags of %s: %w", cur.Repo, err)
	}
	var higher, children []version.Tag
	for _, t := range tags {
		o, ok := scheme.Parse(t)
		if !ok || !scope.Allows(o.Parts) {
			continue
		}
		switch {
		case v.IsParentOf(o):
			children = append(children, o)
		case o.Group() == v.Group() && version.CompareTags(o, v) > 0:
			higher = append(higher, o)
		}
	}
	version.SortTagsDesc(higher)
	version.SortTagsDesc(children)

	out := make([]candidate, 0, len(higher)+1+len(children))
	for _, o := range higher {
		out = append(out, candidate{tag: o.Name, retag: true})
	}
	out = append(out, own)
	for _, o := range children {
		out = append(out, candidate{tag: o.Name})
	}
	return out, nil
}

// fallback finds older releases for a tag without a version (latest, stable)
// whose current image (digest) is too new.
//
// It reads the repository's tags with each tag scheme in turn (see
// version.SchemesFor), groups them into release lines, and checks the newest
// few tags of each line, biggest lines first, for one with the same digest:
// that is the release the tag points to. The older releases in that line,
// newest first, become candidates that keep the running tag. The note
// describes what was found, for logging.
func fallback(ctx context.Context, reg Registry, cur Current, opts Options, digest string) ([]candidate, string, error) {
	tags, err := reg.Tags(ctx, cur.Repo)
	if err != nil {
		return nil, "", fmt.Errorf("list tags of %s: %w", cur.Repo, err)
	}

	probes := 0
	var tried []string
	for _, sch := range version.SchemesFor(cur.Repo, opts.Scheme) {
		groups := map[string][]version.Tag{}
		for _, t := range tags {
			if v, ok := sch.Parse(t); ok && (opts.Constraint == nil || opts.Constraint.Allows(v.Parts)) {
				groups[v.Group()] = append(groups[v.Group()], v)
			}
		}
		if len(groups) == 0 {
			continue
		}
		// Biggest groups first: the main release line has the most tags,
		// one-off and junk tags (commit IDs, bare build numbers) the fewest.
		keys := slices.Collect(maps.Keys(groups))
		for _, k := range keys {
			version.SortTagsDesc(groups[k])
		}
		slices.SortFunc(keys, func(a, b string) int {
			if c := cmp.Compare(len(groups[b]), len(groups[a])); c != 0 {
				return c
			}
			return version.CompareTags(groups[b][0], groups[a][0])
		})

		checked := 0
		for _, k := range keys {
			for _, head := range heads(groups[k]) {
				if probes == maxAnchorProbes {
					break
				}
				ref := cur.Repo + ":" + head.Name
				d, err := reg.Digest(ctx, ref)
				if err != nil {
					return nil, "", fmt.Errorf("resolve %s: %w", ref, err)
				}
				probes++
				checked++
				if d != digest {
					continue
				}
				var out []candidate
				for _, v := range groups[k] {
					if len(out) == maxFallbacks {
						break
					}
					if version.CompareTags(v, head) < 0 {
						out = append(out, candidate{tag: v.Name})
					}
				}
				line := ""
				if head.Line != "" {
					line = ", line " + head.Line
				}
				return out, fmt.Sprintf("%s is %s (%s scheme%s); looking at older releases of that line, keeping the %s tag",
					cur.Tag, head.Name, sch.Name, line, cur.Tag), nil
			}
		}
		tried = append(tried, fmt.Sprintf("%s: %d", sch.Name, checked))
	}
	if len(tried) == 0 {
		return nil, "no version tags in this repository, so older releases cannot be found", nil
	}
	return nil, fmt.Sprintf("none of the version tags checked matches the current %s image (%s), so older releases cannot be found",
		cur.Tag, strings.Join(tried, ", ")), nil
}

// heads picks the tags of a release line (sorted newest first) to compare
// with the floating tag: the newest few, and every build of the newest version.
func heads(group []version.Tag) []version.Tag {
	var out []version.Tag
	for i, t := range group {
		sameVersion := version.Compare(t.Parts, group[0].Parts) == 0
		if i < headsPerGroup || (sameVersion && i < maxNewestBuilds) {
			out = append(out, t)
		} else if !sameVersion {
			break
		}
	}
	return out
}

func built(tag string, created time.Time, age time.Duration) string {
	if created.IsZero() {
		return tag + " has a newer image (build time unknown)"
	}
	return fmt.Sprintf("%s was built %s ago", tag, age.Round(time.Minute))
}
