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

	"github.com/matthew-jones-uk/duller/internal/config"
	"github.com/matthew-jones-uk/duller/internal/docker"
	"github.com/matthew-jones-uk/duller/internal/policy"
	"github.com/matthew-jones-uk/duller/internal/registry"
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

// Run checks every running container once and returns how many failed.
func (u *Updater) Run(ctx context.Context) (failed int, err error) {
	containers, err := u.Docker.Running(ctx)
	if err != nil {
		return 0, fmt.Errorf("list containers: %w", err)
	}
	if u.SelfID != "" && !slices.ContainsFunc(containers, func(c docker.Container) bool { return strings.HasPrefix(c.ID, u.SelfID) }) {
		return 0, fmt.Errorf("own container %s not found among running containers; refusing to run", u.SelfID)
	}
	for _, c := range containers {
		if ctx.Err() != nil {
			return failed, ctx.Err()
		}
		if u.SelfID != "" && strings.HasPrefix(c.ID, u.SelfID) {
			u.Log.Debug("skipping own container", "container", c.Name)
			continue
		}
		if !u.handle(ctx, c) {
			failed++
		}
	}
	return failed, nil
}

// handle processes one container and reports whether it went without error.
func (u *Updater) handle(ctx context.Context, c docker.Container) bool {
	log := u.Log.With("container", c.Name, "image", c.Image)

	settings, err := u.Config.ForContainer(c.Labels)
	if err != nil {
		log.Error("invalid container labels", "error", err)
		return false
	}
	if !settings.Enabled {
		log.Debug("not enabled, ignoring")
		return true
	}
	log.Info("checking container", "min_age", settings.MinAge)
	if len(c.AnonymousVolumes) > 0 && !settings.KeepVolumes {
		log.Warn("skipping: anonymous volumes would be replaced with empty ones; set --keep-anonymous-volumes or label "+config.LabelKeepVols+"=true to reattach them",
			"volumes", strings.Join(c.AnonymousVolumes, ", "))
		return true
	}
	repo, tag, ok := splitImage(c.Image)
	if !ok {
		log.Info("skipping: pinned to a digest or image ID")
		return true
	}

	d, err := policy.Decide(ctx, u.Registry, policy.Current{
		Repo:    repo,
		Tag:     tag,
		Digests: c.ImageDigests,
		Created: c.ImageCreated,
	}, policy.Options{MinAge: settings.MinAge, Constraint: settings.Constraint})
	if err != nil {
		log.Error("check failed", "error", err)
		return false
	}
	if d.Fallback != "" {
		log.Info("tag has no version; matched it to a version tag", "detail", d.Fallback)
	}
	switch d.Action {
	case policy.UpToDate:
		log.Info("up to date", "reason", d.Reason)
		return true
	case policy.Deferred:
		log.Info("deferred: newer images are too new", "reason", d.Reason)
		return true
	}

	log = log.With("target", d.Reference, "digest", d.Digest)
	log.Info("update available", "reason", d.Reason)
	if len(c.Dependents) > 0 {
		// Recreating would leave these pointing at a removed container. We
		// don't know how to handle that safely yet, so fail loudly.
		log.Error("cannot update: other containers depend on this one by ID or name",
			"dependents", strings.Join(c.Dependents, "; "))
		return false
	}
	if u.Config.DryRun {
		return true
	}

	opts := docker.UpdateOptions{
		Pull:           repo + "@" + d.Digest,
		Reference:      d.Reference,
		HealthTimeout:  u.Config.HealthTimeout,
		RemoveOldImage: u.Config.Cleanup,
		KeepVolumes:    settings.KeepVolumes,
	}
	if r, err := ref.New(repo); err == nil {
		opts.ServerAddress = r.Registry
		opts.Username, opts.Password = registry.PullAuth(r.Registry)
	}
	if err := u.Docker.Update(ctx, c.ID, opts); err != nil {
		var rb *docker.ErrRolledBack
		if errors.As(err, &rb) {
			log.Error("update failed, old container restored", "error", rb.Cause)
		} else {
			log.Error("update failed", "error", err)
		}
		return false
	}
	log.Info("updated")
	return true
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
