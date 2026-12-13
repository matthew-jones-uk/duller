// Package updater runs one pass over the running containers: decide what each
// should run, then apply updates.
package updater

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/matthew-jones-uk/duller/internal/config"
	"github.com/matthew-jones-uk/duller/internal/docker"
	"github.com/matthew-jones-uk/duller/internal/policy"
	"github.com/matthew-jones-uk/duller/internal/registry"
	"github.com/matthew-jones-uk/duller/internal/version"
	"github.com/regclient/regclient/types/ref"
)

// Updater holds what a run needs.
type Updater struct {
	Docker   *docker.Client
	Registry *registry.Client
	Config   config.Config
	Log      *slog.Logger
	SelfID   string // container duller runs in, skipped; "" on a host
}

// State is the outcome for one container.
type State string

const (
	UpToDate        State = "up_to_date"
	Deferred        State = "deferred"         // newer images are younger than min-age
	UpdateAvailable State = "update_available" // dry run only
	Skipped         State = "skipped"          // not updated because it would be unsafe (anonymous volumes)
	Failed          State = "failed"           // check or update failed
	Updated         State = "updated"
	RolledBack      State = "rolled_back" // update failed; the old container was restored
)

// Result describes what happened to one managed container.
type Result struct {
	Container string
	Image     string // image reference before the run
	State     State
	Err       error // set for Failed and RolledBack

	ImageCreated time.Time // build time of the image running after the run
	FromVersion  string    // version of the image before the run, if known

	// Set when an update was found:
	Target    string    // new image reference
	ToVersion string    // version of the target image, if known
	Built     time.Time // build time of the target image
}

// Report is the outcome of one run.
type Report struct {
	Started  time.Time
	Duration time.Duration
	Results  []Result // managed containers only
	Err      error    // the run could not complete
}

// Failed counts containers that failed or were rolled back.
func (r Report) Failed() int {
	n := 0
	for _, res := range r.Results {
		if res.State == Failed || res.State == RolledBack {
			n++
		}
	}
	return n
}

// OK reports whether the run completed with no failures.
func (r Report) OK() bool { return r.Err == nil && r.Failed() == 0 }

// Run checks every running container once.
func (u *Updater) Run(ctx context.Context) (rep Report) {
	rep.Started = time.Now()
	defer func() { rep.Duration = time.Since(rep.Started) }()

	containers, err := u.Docker.Running(ctx)
	if err != nil {
		rep.Err = fmt.Errorf("list containers: %w", err)
		return rep
	}
	if u.SelfID != "" && !slices.ContainsFunc(containers, func(c docker.Container) bool { return strings.HasPrefix(c.ID, u.SelfID) }) {
		rep.Err = fmt.Errorf("own container %s not found among running containers; refusing to run", u.SelfID)
		return rep
	}
	for _, c := range containers {
		if ctx.Err() != nil {
			rep.Err = ctx.Err()
			return rep
		}
		if u.SelfID != "" && strings.HasPrefix(c.ID, u.SelfID) {
			u.Log.Debug("skipping own container", "container", c.Name)
			continue
		}
		if res, managed := u.handle(ctx, c); managed {
			rep.Results = append(rep.Results, res)
		}
	}
	return rep
}

// handle processes one container. It reports false for containers duller
// does not manage.
func (u *Updater) handle(ctx context.Context, c docker.Container) (Result, bool) {
	log := u.Log.With("container", c.Name, "image", c.Image)
	res := Result{Container: c.Name, Image: c.Image, ImageCreated: c.ImageCreated, FromVersion: c.ImageVersion}
	fail := func(state State, msg string, err error) (Result, bool) {
		log.Error(msg, "error", err)
		res.State, res.Err = state, fmt.Errorf("%s: %w", msg, err)
		return res, true
	}

	settings, err := u.Config.ForContainer(c.Name, c.Labels)
	if err != nil {
		return fail(Failed, "invalid container labels", err)
	}
	if !settings.Enabled {
		log.Debug("not enabled, ignoring")
		return res, false
	}
	log.Info("checking container", "min_age", settings.MinAge)
	if len(c.AnonymousVolumes) > 0 && !settings.KeepVolumes && !settings.DiscardVolumes {
		log.Warn("skipping: anonymous volumes would be replaced with empty ones; set label "+config.LabelKeepVols+"=true to reattach them, or "+config.LabelDiscardVols+"=true to update anyway and discard them",
			"volumes", strings.Join(c.AnonymousVolumes, ", "))
		res.State = Skipped
		return res, true
	}
	repo, tag, ok := splitImage(c.Image)
	if !ok {
		log.Info("ignoring: pinned to a digest or image ID")
		return res, false
	}
	if res.FromVersion == "" {
		if _, ok := version.Parse(tag); ok {
			res.FromVersion = tag
		}
	}

	d, err := policy.Decide(ctx, u.Registry, policy.Current{
		Repo:    repo,
		Tag:     tag,
		Digests: c.ImageDigests,
		Created: c.ImageCreated,
	}, policy.Options{MinAge: settings.MinAge, Constraint: settings.Constraint, Scheme: settings.TagScheme})
	if err != nil {
		return fail(Failed, "check failed", err)
	}
	if d.Fallback != "" {
		log.Info("tag has no version; matched it to a version tag", "detail", d.Fallback)
	}
	switch d.Action {
	case policy.UpToDate:
		log.Info("up to date", "reason", d.Reason)
		res.State = UpToDate
		return res, true
	case policy.Deferred:
		log.Info("deferred: newer images are too new", "reason", d.Reason)
		res.State = Deferred
		return res, true
	}

	res.Target, res.Built = d.Reference, d.Created
	if _, ok := version.Parse(d.Tag); ok {
		res.ToVersion = d.Tag
	}
	log = log.With("target", d.Reference, "digest", d.Digest)
	log.Info("update available", "reason", d.Reason)
	if len(c.Dependents) > 0 {
		// Recreating would leave these pointing at a removed container. We
		// don't know how to handle that safely yet, so fail loudly.
		return fail(Failed, "cannot update", fmt.Errorf("other containers depend on this one by ID or name: %s", strings.Join(c.Dependents, "; ")))
	}
	if u.Config.DryRun {
		res.State = UpdateAvailable
		return res, true
	}

	opts := docker.UpdateOptions{
		Pull:           repo + "@" + d.Digest,
		Reference:      d.Reference,
		HealthTimeout:  settings.HealthTimeout,
		RemoveOldImage: u.Config.Cleanup,
		KeepVolumes:    settings.KeepVolumes,
		DiscardVolumes: settings.DiscardVolumes,
		NoRollback:     !settings.Rollback,
	}
	if r, err := ref.New(repo); err == nil {
		opts.ServerAddress = r.Registry
		opts.Username, opts.Password = registry.PullAuth(r.Registry)
	}
	if len(c.AnonymousVolumes) > 0 && settings.DiscardVolumes {
		log.Warn("discarding anonymous volumes: the new container gets fresh ones and the old ones are deleted once it is healthy",
			"volumes", strings.Join(c.AnonymousVolumes, ", "))
	}
	if err := u.Docker.Update(ctx, c.ID, opts); err != nil {
		var rb *docker.ErrRolledBack
		if errors.As(err, &rb) {
			return fail(RolledBack, "update failed, old container restored", rb.Cause)
		}
		return fail(Failed, "update failed", err)
	}
	log.Info("updated")
	res.State = Updated
	res.ImageCreated = d.Created
	return res, true
}

// splitImage splits an image reference into repository and tag, defaulting
// the tag to "latest". It reports false for digest-pinned references and
// bare image IDs, which duller leaves alone.
func splitImage(image string) (repo, tag string, ok bool) {
	if strings.Contains(image, "@") || strings.HasPrefix(image, "sha256:") {
		return "", "", false
	}
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[:i], image[i+1:], true
	}
	return image, "latest", true
}
