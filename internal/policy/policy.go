// Package policy decides which image a container should move to, given the
// image it runs, the tags in its repository and a minimum image age.
package policy

import (
	"context"
	"fmt"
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
	Now        func() time.Time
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
	maxAnchorProbes = 20 // version tags checked to find which one a floating tag is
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
	v, ok := version.Parse(cur.Tag)
	if !ok {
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
	var higher, children []version.Version
	for _, t := range tags {
		o, ok := version.Parse(t)
		if !ok || !v.SameFamily(o) || !scope.Allows(o.Parts) {
			continue
		}
		switch {
		case v.IsParentOf(o):
			children = append(children, o)
		case len(o.Parts) == len(v.Parts) && version.Compare(o.Parts, v.Parts) > 0:
			higher = append(higher, o)
		}
	}
	version.SortDesc(higher)
	version.SortDesc(children)

	out := make([]candidate, 0, len(higher)+1+len(children))
	for _, o := range higher {
		out = append(out, candidate{tag: o.Tag, retag: true})
	}
	out = append(out, own)
	for _, o := range children {
		out = append(out, candidate{tag: o.Tag})
	}
	return out, nil
}

// fallback finds older releases for a tag without a version whose current
// image (digest) is too new. It matches the tag to the version tag sharing
// its digest, then returns lower versions of the same shape and variant,
// newest first, as candidates that keep the running tag. The note describes
// what was found, for logging.
func fallback(ctx context.Context, reg Registry, cur Current, opts Options, digest string) ([]candidate, string, error) {
	tags, err := reg.Tags(ctx, cur.Repo)
	if err != nil {
		return nil, "", fmt.Errorf("list tags of %s: %w", cur.Repo, err)
	}
	var versions []version.Version
	for _, t := range tags {
		if v, ok := version.Parse(t); ok && (opts.Constraint == nil || opts.Constraint.Allows(v.Parts)) {
			versions = append(versions, v)
		}
	}
	version.SortDesc(versions)

	var anchor *version.Version
	for i := range min(len(versions), maxAnchorProbes) {
		ref := cur.Repo + ":" + versions[i].Tag
		d, err := reg.Digest(ctx, ref)
		if err != nil {
			return nil, "", fmt.Errorf("resolve %s: %w", ref, err)
		}
		if d == digest {
			anchor = &versions[i]
			break
		}
	}
	if anchor == nil {
		return nil, fmt.Sprintf("no version tag matches the current %s image (checked the %d highest), so older releases cannot be found",
			cur.Tag, min(len(versions), maxAnchorProbes)), nil
	}

	var out []candidate
	for _, v := range versions {
		if len(out) == maxFallbacks {
			break
		}
		if anchor.SameFamily(v) && len(v.Parts) == len(anchor.Parts) && version.Compare(v.Parts, anchor.Parts) < 0 {
			out = append(out, candidate{tag: v.Tag})
		}
	}
	return out, fmt.Sprintf("%s is %s; looking at older releases of that version line, keeping the %s tag", cur.Tag, anchor.Tag, cur.Tag), nil
}

func built(tag string, created time.Time, age time.Duration) string {
	if created.IsZero() {
		return tag + " has a newer image (build time unknown)"
	}
	return fmt.Sprintf("%s was built %s ago", tag, age.Round(time.Minute))
}
