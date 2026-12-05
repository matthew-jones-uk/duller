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
}

type candidate struct {
	tag   string
	retag bool // the container's reference moves to this tag
}

// Decide picks the newest acceptable image for cur.
//
// Candidates are checked newest first:
//  1. higher versions with the same shape and variant (16.2.1 -> 16.2.3), in scope;
//  2. the running tag itself, which may have been rebuilt;
//  3. more specific tags under the running tag (16 -> 16.4.1), so a floating
//     tag whose latest build is too new can fall back to an older release.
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
	checked := map[string]bool{} // digests already found too new
	finish := func() Decision {
		if len(tooNew) == 0 {
			return Decision{Action: UpToDate, Reason: "running the newest eligible image"}
		}
		shown := tooNew[:min(len(tooNew), 3)]
		more := ""
		if len(tooNew) > len(shown) {
			more = fmt.Sprintf(" and %d more", len(tooNew)-len(shown))
		}
		return Decision{
			Action: Deferred,
			Reason: fmt.Sprintf("newer images are younger than %s: %s%s", opts.MinAge, strings.Join(shown, ", "), more),
		}
	}

	for _, c := range cands {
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
		if created.IsZero() {
			tooNew = append(tooNew, c.tag+" (build time unknown)")
			continue
		}
		// A higher version tag is an upgrade even if it was built earlier
		// (e.g. a backported patch release). For the running tag and its more
		// specific tags, an image no newer than the running one ends the search.
		if !c.retag && !cur.Created.IsZero() && !created.After(cur.Created) {
			return finish(), nil
		}
		age := now().Sub(created)
		if age < opts.MinAge {
			tooNew = append(tooNew, fmt.Sprintf("%s (%s old)", c.tag, age.Round(time.Minute)))
			continue
		}
		refTag := cur.Tag
		if c.retag {
			refTag = c.tag
		}
		return Decision{
			Action:    Update,
			Reason:    fmt.Sprintf("%s was built %s ago", c.tag, age.Round(time.Minute)),
			Tag:       c.tag,
			Digest:    digest,
			Created:   created,
			Reference: cur.Repo + ":" + refTag,
		}, nil
	}
	return finish(), nil
}

func candidates(ctx context.Context, reg Registry, cur Current, opts Options) ([]candidate, error) {
	own := candidate{tag: cur.Tag}
	v, ok := version.Parse(cur.Tag)
	if !ok {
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
