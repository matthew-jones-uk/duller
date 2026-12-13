// Package docker inspects running containers and recreates them on a new
// image, rolling back if the new container fails to start.
package docker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
)

// Client talks to the Docker daemon given by the environment (DOCKER_HOST etc).
type Client struct {
	api *client.Client
	log *slog.Logger
}

// New connects to the Docker daemon.
func New(log *slog.Logger) (*Client, error) {
	api, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	return &Client{api: api, log: log}, nil
}

// Close releases the client's connections.
func (c *Client) Close() error { return c.api.Close() }

// Platform returns the daemon's platform, e.g. "linux/arm64", which may differ
// from the platform duller itself runs on (Docker Desktop, remote DOCKER_HOST).
func (c *Client) Platform(ctx context.Context) (string, error) {
	info, err := c.api.Info(ctx)
	if err != nil {
		return "", err
	}
	arch := info.Architecture
	switch arch {
	case "x86_64":
		arch = "amd64"
	case "aarch64":
		arch = "arm64"
	case "armv7l":
		arch = "arm/v7"
	case "armv6l":
		arch = "arm/v6"
	}
	return info.OSType + "/" + arch, nil
}

// Container is a running container and the image it uses.
type Container struct {
	ID     string
	Name   string
	Image  string // image reference from the container config, e.g. "postgres:16"
	Labels map[string]string

	ImageID      string
	ImageDigests []string  // "sha256:..." digests the image is known by in registries
	ImageCreated time.Time // zero if unknown
	ImageVersion string    // org.opencontainers.image.version label of the image, if set

	// AnonymousVolumes are the paths of anonymous volumes, which a plain
	// recreate would replace with empty ones.
	AnonymousVolumes []string
	// Dependents are containers (running or not) that refer to this one by
	// ID or name and would break if it were recreated, with how they refer
	// to it, e.g. "web (network_mode)".
	Dependents []string
}

// Running lists running containers with their image details. It inspects
// stopped containers too, to find dependents.
func (c *Client) Running(ctx context.Context) ([]Container, error) {
	list, err := c.api.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, err
	}
	all := make([]container.InspectResponse, 0, len(list))
	for _, s := range list {
		ctr, err := c.api.ContainerInspect(ctx, s.ID)
		if err != nil {
			return nil, fmt.Errorf("inspect %s: %w", s.ID, err)
		}
		all = append(all, ctr)
	}

	out := []Container{}
	for _, ctr := range all {
		if ctr.State == nil || !ctr.State.Running {
			continue
		}
		img, err := c.api.ImageInspect(ctx, ctr.Image)
		if err != nil {
			return nil, fmt.Errorf("inspect image of %s: %w", ctr.Name, err)
		}
		var digests []string
		for _, rd := range img.RepoDigests {
			if _, d, ok := strings.Cut(rd, "@"); ok {
				digests = append(digests, d)
			}
		}
		created, _ := time.Parse(time.RFC3339Nano, img.Created)
		var imgVersion string
		if img.Config != nil {
			imgVersion = img.Config.Labels["org.opencontainers.image.version"]
		}
		var anon []string
		for _, m := range anonymousVolumes(ctr) {
			anon = append(anon, m.Target)
		}
		out = append(out, Container{
			ID:           ctr.ID,
			Name:         strings.TrimPrefix(ctr.Name, "/"),
			Image:        ctr.Config.Image,
			Labels:       ctr.Config.Labels,
			ImageID:      img.ID,
			ImageDigests: digests,
			ImageCreated: created,
			ImageVersion: imgVersion,

			AnonymousVolumes: anon,
			Dependents:       dependents(ctr, all),
		})
	}
	return out, nil
}

// dependents lists the containers in all that refer to target by ID or name
// through a shared network, IPC or PID namespace, --volumes-from or --link.
func dependents(target container.InspectResponse, all []container.InspectResponse) []string {
	name := strings.TrimPrefix(target.Name, "/")
	refersTo := func(s string) bool {
		s = strings.TrimPrefix(s, "/")
		return s == name || (len(s) >= 12 && strings.HasPrefix(target.ID, s))
	}
	var out []string
	for _, o := range all {
		if o.ID == target.ID || o.HostConfig == nil {
			continue
		}
		hc := o.HostConfig
		var how []string
		if hc.NetworkMode.IsContainer() && refersTo(hc.NetworkMode.ConnectedContainer()) {
			how = append(how, "network_mode")
		}
		if hc.IpcMode.IsContainer() && refersTo(hc.IpcMode.Container()) {
			how = append(how, "ipc")
		}
		if hc.PidMode.IsContainer() && refersTo(hc.PidMode.Container()) {
			how = append(how, "pid")
		}
		for _, v := range hc.VolumesFrom {
			if src, _, _ := strings.Cut(v, ":"); refersTo(src) {
				how = append(how, "volumes_from")
			}
		}
		for _, l := range hc.Links {
			// "/target:/dependent/alias"
			if src, _, _ := strings.Cut(l, ":"); refersTo(src) {
				how = append(how, "link")
			}
		}
		if len(how) > 0 {
			out = append(out, fmt.Sprintf("%s (%s)", strings.TrimPrefix(o.Name, "/"), strings.Join(how, ", ")))
		}
	}
	return out
}

var (
	containerIDRE = regexp.MustCompile(`/containers/([0-9a-f]{64})/`)
	shortIDRE     = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
)

// SelfID returns the ID (or an ID prefix of at least 12 characters) of the
// container duller runs in, or "" when it runs directly on a host. Inside a
// container whose ID cannot be found it returns an error, since duller could
// otherwise recreate itself mid-run.
func SelfID() (string, error) {
	if f, err := os.Open("/proc/self/mountinfo"); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if m := containerIDRE.FindStringSubmatch(sc.Text()); m != nil {
				return m[1], nil
			}
		}
	}
	if _, err := os.Stat("/.dockerenv"); err != nil {
		return "", nil // not in a container
	}
	// Docker sets the hostname to the short container ID unless overridden.
	if h, err := os.Hostname(); err == nil && shortIDRE.MatchString(h) {
		return h, nil
	}
	return "", fmt.Errorf("running in a container but could not determine its ID (from /proc/self/mountinfo or the hostname)")
}

// UpdateOptions control Update.
type UpdateOptions struct {
	// Pull is the image to pull (repo@digest).
	Pull string
	// Reference is the image reference the new container is created with
	// (repo:tag). The pulled image is tagged with it locally.
	Reference string
	// Registry and credentials used for the pull, if any.
	Username, Password, ServerAddress string
	// HealthTimeout is how long to wait for the new container to become
	// healthy (or, without a healthcheck, to stay running).
	HealthTimeout time.Duration
	// RemoveOldImage removes the previous image after a successful update.
	RemoveOldImage bool
	// KeepVolumes reattaches the old container's anonymous volumes.
	KeepVolumes bool
	// DiscardVolumes gives the new container fresh anonymous volumes and
	// deletes the old container's once the update succeeds. With neither
	// KeepVolumes nor DiscardVolumes, Update refuses containers that have
	// anonymous volumes; with both, it refuses every container.
	DiscardVolumes bool
	// NoRollback leaves a new container that fails to start or become
	// healthy in place, keeping the old one stopped under its backup name,
	// instead of restoring the old one. Failures before the new container
	// exists still restore the old one, since nothing else would be running.
	NoRollback bool
}

// ErrRolledBack wraps the cause of a failed update after the old container
// was restored.
type ErrRolledBack struct{ Cause error }

func (e *ErrRolledBack) Error() string { return "rolled back: " + e.Cause.Error() }
func (e *ErrRolledBack) Unwrap() error { return e.Cause }

// ErrNotRolledBack wraps the cause of a failed update that was left in place
// because rollback is disabled.
type ErrNotRolledBack struct {
	Cause  error
	Backup string // name the old, stopped container is kept under
}

func (e *ErrNotRolledBack) Error() string {
	return fmt.Sprintf("rollback disabled: new container left in place, old container kept stopped as %s: %v", e.Backup, e.Cause)
}
func (e *ErrNotRolledBack) Unwrap() error { return e.Cause }

// Update pulls a new image and recreates the container on it with the same
// configuration. If the new container fails to start, it is removed and the
// old one is restored.
func (c *Client) Update(ctx context.Context, id string, opts UpdateOptions) error {
	old, err := c.api.ContainerInspect(ctx, id)
	if err != nil {
		return fmt.Errorf("inspect: %w", err)
	}
	name := strings.TrimPrefix(old.Name, "/")
	log := c.log.With("container", name)

	if err := c.pull(ctx, opts); err != nil {
		return fmt.Errorf("pull %s: %w", opts.Pull, err)
	}
	if err := c.api.ImageTag(ctx, opts.Pull, opts.Reference); err != nil {
		return fmt.Errorf("tag %s as %s: %w", opts.Pull, opts.Reference, err)
	}
	oldImage, err := c.api.ImageInspect(ctx, old.Image)
	if err != nil {
		return fmt.Errorf("inspect old image: %w", err)
	}
	newImage, err := c.api.ImageInspect(ctx, opts.Reference)
	if err != nil {
		return fmt.Errorf("inspect new image: %w", err)
	}

	cfg := containerConfig(old, oldImage, opts.Reference)
	hostCfg := *old.HostConfig
	mounts, err := volumeMounts(old, opts)
	if err != nil {
		return err
	}
	hostCfg.Mounts = mounts
	firstNet, extraNets := networks(old)

	// Move the old container out of the way, keeping it for rollback.
	backup := fmt.Sprintf("%s-duller-old-%d", name, time.Now().Unix())
	if err := c.api.ContainerRename(ctx, id, backup); err != nil {
		return fmt.Errorf("rename to %s: %w", backup, err)
	}
	log.Info("stopping old container")
	if err := c.api.ContainerStop(ctx, id, container.StopOptions{}); err != nil {
		return c.rollback(ctx, log, id, name, "", fmt.Errorf("stop: %w", err), false)
	}

	created, err := c.api.ContainerCreate(ctx, cfg, &hostCfg, firstNet, nil, name)
	if err != nil {
		return c.rollback(ctx, log, id, name, "", fmt.Errorf("create: %w", err), false)
	}
	newID := created.ID
	for netName, ep := range extraNets {
		if err := c.api.NetworkConnect(ctx, netName, newID, ep); err != nil {
			return c.failNew(ctx, log, id, name, backup, newID, fmt.Errorf("connect network %s: %w", netName, err), opts)
		}
	}
	log.Info("starting new container", "image", opts.Reference, "digest", opts.Pull)
	if err := c.api.ContainerStart(ctx, newID, container.StartOptions{}); err != nil {
		return c.failNew(ctx, log, id, name, backup, newID, fmt.Errorf("start: %w", err), opts)
	}
	if err := c.waitHealthy(ctx, log, newID, opts.HealthTimeout); err != nil {
		return c.failNew(ctx, log, id, name, backup, newID, err, opts)
	}

	// RemoveVolumes deletes only the container's anonymous volumes; named
	// volumes and bind mounts are never removed by it.
	if err := c.api.ContainerRemove(ctx, id, container.RemoveOptions{RemoveVolumes: opts.DiscardVolumes}); err != nil {
		log.Warn("could not remove old container", "name", backup, "error", err)
	}
	if opts.RemoveOldImage && oldImage.ID != newImage.ID {
		if _, err := c.api.ImageRemove(ctx, oldImage.ID, image.RemoveOptions{}); err != nil {
			log.Warn("could not remove old image", "image", oldImage.ID, "error", err)
		}
	}
	return nil
}

func (c *Client) pull(ctx context.Context, opts UpdateOptions) error {
	var auth string
	if opts.Username != "" || opts.Password != "" {
		var err error
		auth, err = registry.EncodeAuthConfig(registry.AuthConfig{
			Username:      opts.Username,
			Password:      opts.Password,
			ServerAddress: opts.ServerAddress,
		})
		if err != nil {
			return err
		}
	}
	rc, err := c.api.ImagePull(ctx, opts.Pull, image.PullOptions{RegistryAuth: auth})
	if err != nil {
		return err
	}
	defer rc.Close()
	// The pull runs while the progress stream is read; errors appear in it.
	return readPullStream(rc)
}

// failNew handles a failure once the new container exists: roll back, or,
// with noRollback, leave everything as it is.
func (c *Client) failNew(ctx context.Context, log *slog.Logger, oldID, name, backup, newID string, cause error, opts UpdateOptions) error {
	if opts.NoRollback {
		log.Error("update failed; rollback disabled, leaving the new container in place", "error", cause, "old_container", backup)
		return &ErrNotRolledBack{Cause: cause, Backup: backup}
	}
	return c.rollback(ctx, log, oldID, name, newID, cause, opts.DiscardVolumes)
}

// rollback removes the new container (if any) and restores the old one.
// With removeVolumes, the new container's own anonymous volumes (fresh ones,
// when discarding the old) are removed with it. It returns cause wrapped in
// ErrRolledBack, or a combined error if the rollback itself failed.
func (c *Client) rollback(ctx context.Context, log *slog.Logger, oldID, name, newID string, cause error, removeVolumes bool) error {
	log.Error("update failed, rolling back", "error", cause)
	// Use a fresh context so a cancelled run still restores the container.
	ctx = context.WithoutCancel(ctx)
	if newID != "" {
		if err := c.api.ContainerRemove(ctx, newID, container.RemoveOptions{Force: true, RemoveVolumes: removeVolumes}); err != nil {
			return fmt.Errorf("%w; rollback failed removing new container: %v", cause, err)
		}
	}
	if err := c.api.ContainerRename(ctx, oldID, name); err != nil {
		return fmt.Errorf("%w; rollback failed renaming old container back: %v", cause, err)
	}
	if err := c.api.ContainerStart(ctx, oldID, container.StartOptions{}); err != nil {
		return fmt.Errorf("%w; rollback failed restarting old container: %v", cause, err)
	}
	return &ErrRolledBack{Cause: cause}
}

// Docker's healthcheck defaults, used when the healthcheck leaves them unset.
const (
	defaultHealthInterval = 30 * time.Second
	defaultHealthTimeout  = 30 * time.Second
	// healthMargin is added to a healthcheck's own timing to allow for the
	// container starting up and the probe running.
	healthMargin = 10 * time.Second
)

// healthWait is how long to wait for a container with healthcheck hc: the
// configured timeout, or longer if the healthcheck can't report a result in
// that time. Docker only reports healthy after a probe succeeds, and probes
// run every interval (failures during the start period don't count), so the
// first useful result can take up to start period + interval + probe timeout.
func healthWait(hc *container.HealthConfig, configured time.Duration) time.Duration {
	if hc == nil || len(hc.Test) == 0 || hc.Test[0] == "NONE" {
		return configured
	}
	interval, timeout := hc.Interval, hc.Timeout
	if interval <= 0 {
		interval = defaultHealthInterval
	}
	if timeout <= 0 {
		timeout = defaultHealthTimeout
	}
	return max(configured, hc.StartPeriod+interval+timeout+healthMargin)
}

// waitHealthy waits until the container is healthy, or, without a
// healthcheck, is still running when the timeout ends. A healthcheck that
// runs too rarely to answer within the timeout extends it (see healthWait).
func (c *Client) waitHealthy(ctx context.Context, log *slog.Logger, id string, configured time.Duration) error {
	start := time.Now()
	var deadline time.Time
	timeout := configured
	for {
		ctr, err := c.api.ContainerInspect(ctx, id)
		if err != nil {
			return fmt.Errorf("inspect new container: %w", err)
		}
		if deadline.IsZero() {
			if ctr.Config != nil {
				timeout = healthWait(ctr.Config.Healthcheck, configured)
			}
			if timeout > configured {
				log.Info("waiting longer for the healthcheck", "health_timeout", timeout, "configured", configured)
			}
			deadline = start.Add(timeout)
		}
		st := ctr.State
		if !st.Running || st.Restarting {
			return fmt.Errorf("new container is %s (exit code %d)", st.Status, st.ExitCode)
		}
		if st.Health != nil {
			switch st.Health.Status {
			case container.Healthy:
				return nil
			case container.Unhealthy:
				return fmt.Errorf("new container is unhealthy")
			}
		}
		if time.Now().After(deadline) {
			if st.Health != nil && st.Health.Status == container.Starting {
				return fmt.Errorf("new container not healthy after %s", timeout)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// containerConfig builds the new container's config from the old one. Values
// the old image supplied as defaults are removed so the new image's defaults
// apply; values the user set are kept.
func containerConfig(old container.InspectResponse, oldImage image.InspectResponse, reference string) *container.Config {
	cfg := *old.Config
	cfg.Image = reference
	// Docker defaults the hostname to the short container ID; let the new
	// container get its own.
	if strings.HasPrefix(old.ID, cfg.Hostname) {
		cfg.Hostname = ""
	}
	// A container sharing another container's network (network_mode:
	// container:<x> or Compose's service:<x>) reports that container's
	// hostname, and the daemon rejects a hostname, MAC address or exposed
	// ports on such a container. With the host's network the hostname is the
	// host's, which an empty one gives anyway.
	var mode container.NetworkMode
	if old.HostConfig != nil {
		mode = old.HostConfig.NetworkMode
	}
	if mode.IsContainer() || mode.IsHost() {
		cfg.Hostname, cfg.Domainname = "", ""
		cfg.MacAddress = "" //nolint:staticcheck // deprecated field, but still sent to the daemon
		if mode.IsContainer() {
			cfg.ExposedPorts = nil
		}
	}
	img := oldImage.Config
	if img == nil {
		return &cfg
	}

	cfg.Env = slices.DeleteFunc(slices.Clone(cfg.Env), func(e string) bool { return slices.Contains(img.Env, e) })
	if slices.Equal(cfg.Cmd, img.Cmd) {
		cfg.Cmd = nil
	}
	if slices.Equal(cfg.Entrypoint, img.Entrypoint) {
		cfg.Entrypoint = nil
	}
	if cfg.WorkingDir == img.WorkingDir {
		cfg.WorkingDir = ""
	}
	if cfg.User == img.User {
		cfg.User = ""
	}
	if cfg.StopSignal == img.StopSignal {
		cfg.StopSignal = ""
	}
	if cfg.Labels != nil {
		cfg.Labels = maps.Clone(cfg.Labels)
		for k, v := range img.Labels {
			if cfg.Labels[k] == v {
				delete(cfg.Labels, k)
			}
		}
	}
	if cfg.ExposedPorts != nil {
		cfg.ExposedPorts = maps.Clone(cfg.ExposedPorts)
		for p := range img.ExposedPorts {
			delete(cfg.ExposedPorts, nat.Port(p))
		}
	}
	if cfg.Volumes != nil {
		cfg.Volumes = maps.Clone(cfg.Volumes)
		for v := range img.Volumes {
			delete(cfg.Volumes, v)
		}
	}
	if img.Healthcheck != nil && cfg.Healthcheck != nil &&
		slices.Equal(cfg.Healthcheck.Test, img.Healthcheck.Test) &&
		cfg.Healthcheck.Interval == img.Healthcheck.Interval &&
		cfg.Healthcheck.Timeout == img.Healthcheck.Timeout &&
		cfg.Healthcheck.Retries == img.Healthcheck.Retries {
		cfg.Healthcheck = nil
	}
	return &cfg
}

// volumeMounts returns the new container's HostConfig.Mounts: the old ones,
// plus the old anonymous volumes when keeping them. Discarding adds nothing:
// Docker creates fresh anonymous volumes for the new image's VOLUME paths.
func volumeMounts(old container.InspectResponse, opts UpdateOptions) ([]mount.Mount, error) {
	if opts.KeepVolumes && opts.DiscardVolumes {
		return nil, fmt.Errorf("both keeping and discarding anonymous volumes requested")
	}
	anon := anonymousVolumes(old)
	switch {
	case len(anon) == 0 || opts.DiscardVolumes:
		return old.HostConfig.Mounts, nil
	case opts.KeepVolumes:
		return append(slices.Clone(old.HostConfig.Mounts), anon...), nil
	default:
		return nil, fmt.Errorf("container has anonymous volumes and neither keeping nor discarding them is enabled")
	}
}

// anonymousVolumes returns mounts that reattach the old container's anonymous
// volumes: volumes Docker created for image VOLUME paths (or -v /path) that the
// container's own settings do not name. Paths already covered by a bind or
// mount in HostConfig are skipped.
func anonymousVolumes(old container.InspectResponse) []mount.Mount {
	covered := map[string]bool{}
	for _, b := range old.HostConfig.Binds {
		// src:dst[:opts]
		if parts := strings.Split(b, ":"); len(parts) >= 2 {
			covered[parts[1]] = true
		}
	}
	for _, m := range old.HostConfig.Mounts {
		covered[m.Target] = true
	}
	var out []mount.Mount
	for _, mp := range old.Mounts {
		if mp.Type != mount.TypeVolume || mp.Name == "" || covered[mp.Destination] {
			continue
		}
		out = append(out, mount.Mount{
			Type:     mount.TypeVolume,
			Source:   mp.Name,
			Target:   mp.Destination,
			ReadOnly: !mp.RW,
		})
	}
	return out
}

// networks splits the old container's networks into the one to attach at
// create time and the rest to connect afterwards, dropping runtime-assigned
// fields. Containers using host, none or another container's network keep
// that mode through HostConfig and get no endpoints.
func networks(old container.InspectResponse) (*network.NetworkingConfig, map[string]*network.EndpointSettings) {
	mode := old.HostConfig.NetworkMode
	if mode.IsHost() || mode.IsNone() || mode.IsContainer() || old.NetworkSettings == nil {
		return nil, nil
	}
	shortID := old.ID[:12]
	var first *network.NetworkingConfig
	extra := map[string]*network.EndpointSettings{}
	// Attach the network named by NetworkMode first, as Docker expects.
	names := slices.Sorted(maps.Keys(old.NetworkSettings.Networks))
	if i := slices.Index(names, string(mode)); i > 0 {
		names[0], names[i] = names[i], names[0]
	}
	for _, n := range names {
		ep := old.NetworkSettings.Networks[n]
		clean := &network.EndpointSettings{
			IPAMConfig: ep.IPAMConfig,
			Links:      ep.Links,
			DriverOpts: ep.DriverOpts,
			Aliases:    slices.DeleteFunc(slices.Clone(ep.Aliases), func(a string) bool { return a == shortID }),
		}
		if first == nil {
			first = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{n: clean}}
		} else {
			extra[n] = clean
		}
	}
	return first, extra
}

// readPullStream drains a pull progress stream, returning the first error
// message it reports.
func readPullStream(r io.Reader) error {
	dec := json.NewDecoder(r)
	for {
		var msg struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if msg.Error != "" {
			return fmt.Errorf("%s", msg.Error)
		}
	}
}
