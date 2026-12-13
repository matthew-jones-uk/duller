package docker

import (
	"slices"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const oldID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestContainerConfig(t *testing.T) {
	old := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: oldID},
		Config: &container.Config{
			Hostname:     oldID[:12],
			Image:        "postgres:16",
			Env:          []string{"PATH=/usr/bin", "PG_VERSION=16.3", "POSTGRES_PASSWORD=secret"},
			Cmd:          []string{"postgres"},
			Entrypoint:   []string{"docker-entrypoint.sh"},
			WorkingDir:   "/",
			Labels:       map[string]string{"maintainer": "pg", "duller.enable": "true"},
			ExposedPorts: nat.PortSet{"5432/tcp": {}, "9000/tcp": {}},
			Volumes:      map[string]struct{}{"/var/lib/postgresql/data": {}},
		},
	}
	img := image.InspectResponse{Config: &dockerspec.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{
		Env:          []string{"PATH=/usr/bin", "PG_VERSION=16.3"},
		Cmd:          []string{"postgres"},
		Entrypoint:   []string{"docker-entrypoint.sh"},
		WorkingDir:   "/",
		Labels:       map[string]string{"maintainer": "pg"},
		ExposedPorts: map[string]struct{}{"5432/tcp": {}},
		Volumes:      map[string]struct{}{"/var/lib/postgresql/data": {}},
	}}}

	cfg := containerConfig(old, img, "postgres:16")

	if cfg.Image != "postgres:16" || cfg.Hostname != "" {
		t.Errorf("image/hostname = %q/%q", cfg.Image, cfg.Hostname)
	}
	if !slices.Equal(cfg.Env, []string{"POSTGRES_PASSWORD=secret"}) {
		t.Errorf("Env = %v, want only the user-set variable", cfg.Env)
	}
	if cfg.Cmd != nil || cfg.Entrypoint != nil || cfg.WorkingDir != "" {
		t.Errorf("image defaults kept: cmd=%v entrypoint=%v wd=%q", cfg.Cmd, cfg.Entrypoint, cfg.WorkingDir)
	}
	if len(cfg.Labels) != 1 || cfg.Labels["duller.enable"] != "true" {
		t.Errorf("Labels = %v", cfg.Labels)
	}
	if _, ok := cfg.ExposedPorts["9000/tcp"]; !ok || len(cfg.ExposedPorts) != 1 {
		t.Errorf("ExposedPorts = %v", cfg.ExposedPorts)
	}
	if len(cfg.Volumes) != 0 {
		t.Errorf("Volumes = %v", cfg.Volumes)
	}
	// The old container's config must not be modified.
	if len(old.Config.Env) != 3 || len(old.Config.Labels) != 2 {
		t.Error("containerConfig modified the old config")
	}
}

func TestNetworks(t *testing.T) {
	old := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID:         oldID,
			HostConfig: &container.HostConfig{NetworkMode: "frontend"},
		},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
			"backend":  {IPAddress: "172.18.0.2", Aliases: []string{"db", oldID[:12]}},
			"frontend": {IPAddress: "172.19.0.2", NetworkID: "n1", EndpointID: "e1"},
		}},
	}
	first, extra := networks(old)
	if first == nil || first.EndpointsConfig["frontend"] == nil || len(first.EndpointsConfig) != 1 {
		t.Fatalf("first = %+v, want frontend", first)
	}
	if ep := first.EndpointsConfig["frontend"]; ep.IPAddress != "" || ep.NetworkID != "" || ep.EndpointID != "" {
		t.Errorf("runtime fields kept: %+v", ep)
	}
	be := extra["backend"]
	if be == nil || len(extra) != 1 || !slices.Equal(be.Aliases, []string{"db"}) {
		t.Errorf("extra = %+v", extra)
	}

	old.HostConfig.NetworkMode = "host"
	if first, extra := networks(old); first != nil || extra != nil {
		t.Error("host network mode should get no endpoints")
	}
}

func TestAnonymousVolumes(t *testing.T) {
	old := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID: oldID,
			HostConfig: &container.HostConfig{
				Binds:  []string{"pgconf:/etc/postgresql:ro", "/srv/logs:/var/log"},
				Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "named", Target: "/named"}},
			},
		},
		Mounts: []container.MountPoint{
			{Type: mount.TypeVolume, Name: "3f2a", Destination: "/var/lib/postgresql/data", RW: true},
			{Type: mount.TypeVolume, Name: "pgconf", Destination: "/etc/postgresql"},
			{Type: mount.TypeBind, Source: "/srv/logs", Destination: "/var/log", RW: true},
			{Type: mount.TypeVolume, Name: "named", Destination: "/named", RW: true},
			{Type: mount.TypeVolume, Name: "9c1b", Destination: "/cache"},
		},
	}
	got := anonymousVolumes(old)
	want := []mount.Mount{
		{Type: mount.TypeVolume, Source: "3f2a", Target: "/var/lib/postgresql/data"},
		{Type: mount.TypeVolume, Source: "9c1b", Target: "/cache", ReadOnly: true},
	}
	if !slices.Equal(got, want) {
		t.Errorf("anonymousVolumes = %+v, want %+v", got, want)
	}
}

func TestVolumeMounts(t *testing.T) {
	named := mount.Mount{Type: mount.TypeVolume, Source: "named", Target: "/named"}
	old := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{HostConfig: &container.HostConfig{Mounts: []mount.Mount{named}}},
		Mounts: []container.MountPoint{
			{Type: mount.TypeVolume, Name: "named", Destination: "/named", RW: true},
			{Type: mount.TypeVolume, Name: "9c1b", Destination: "/cache", RW: true},
		},
	}
	if _, err := volumeMounts(old, UpdateOptions{}); err == nil {
		t.Error("anonymous volumes with neither option should be refused")
	}
	if _, err := volumeMounts(old, UpdateOptions{KeepVolumes: true, DiscardVolumes: true}); err == nil {
		t.Error("keep and discard together should be refused")
	}
	got, err := volumeMounts(old, UpdateOptions{KeepVolumes: true})
	if want := []mount.Mount{named, {Type: mount.TypeVolume, Source: "9c1b", Target: "/cache"}}; err != nil || !slices.Equal(got, want) {
		t.Errorf("keep = %+v %v, want %+v", got, err, want)
	}
	// Discarding keeps the named volume and leaves /cache for Docker to
	// create afresh.
	got, err = volumeMounts(old, UpdateOptions{DiscardVolumes: true})
	if err != nil || !slices.Equal(got, []mount.Mount{named}) {
		t.Errorf("discard = %+v %v", got, err)
	}
	none := old
	none.Mounts = old.Mounts[:1]
	if got, err := volumeMounts(none, UpdateOptions{}); err != nil || !slices.Equal(got, []mount.Mount{named}) {
		t.Errorf("no anonymous volumes = %+v %v", got, err)
	}
}

func TestDependents(t *testing.T) {
	mk := func(id, name string, hc container.HostConfig) container.InspectResponse {
		return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{ID: id, Name: "/" + name, HostConfig: &hc}}
	}
	target := mk(oldID, "db", container.HostConfig{})
	all := []container.InspectResponse{
		target,
		mk("1111", "sidecar", container.HostConfig{NetworkMode: "container:" + oldID}),
		mk("2222", "backup", container.HostConfig{VolumesFrom: []string{"db:ro"}}),
		mk("3333", "web", container.HostConfig{Links: []string{"/db:/web/database"}, IpcMode: "container:db"}),
		mk("4444", "other", container.HostConfig{NetworkMode: "bridge", VolumesFrom: []string{"dbx"}}),
		mk("5555", "short", container.HostConfig{PidMode: container.PidMode("container:" + oldID[:12])}),
		mk("6666", "tooshort", container.HostConfig{PidMode: "container:0123"}),
	}
	got := dependents(target, all)
	want := []string{"sidecar (network_mode)", "backup (volumes_from)", "web (ipc, link)", "short (pid)"}
	if !slices.Equal(got, want) {
		t.Errorf("dependents = %q, want %q", got, want)
	}
}

func TestContainerConfigSharedNetwork(t *testing.T) {
	old := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID:         oldID,
			HostConfig: &container.HostConfig{NetworkMode: "container:aaaaaaaaaaaa"},
		},
		Config: &container.Config{
			Hostname:     "shared", // the shared container's hostname
			Domainname:   "example.test",
			Image:        "ghcr.io/example/app:latest",
			ExposedPorts: nat.PortSet{"8080/tcp": {}},
		},
	}
	cfg := containerConfig(old, image.InspectResponse{}, "ghcr.io/example/app:latest")
	if cfg.Hostname != "" || cfg.Domainname != "" || cfg.ExposedPorts != nil {
		t.Errorf("shared network: hostname=%q domain=%q ports=%v, want all cleared", cfg.Hostname, cfg.Domainname, cfg.ExposedPorts)
	}

	// A user-set hostname on a normal network is kept.
	old.HostConfig.NetworkMode = "bridge"
	old.Config.Hostname = "myhost"
	if cfg := containerConfig(old, image.InspectResponse{}, "x"); cfg.Hostname != "myhost" {
		t.Errorf("bridge network: hostname = %q, want myhost", cfg.Hostname)
	}
}

func TestHealthWait(t *testing.T) {
	s := time.Second
	tests := []struct {
		name string
		hc   *container.HealthConfig
		want time.Duration
	}{
		{"no healthcheck", nil, 30 * s},
		{"disabled", &container.HealthConfig{Test: []string{"NONE"}}, 30 * s},
		{"rare probe", &container.HealthConfig{Test: []string{"CMD", "x"}, Interval: 180 * s, Timeout: 10 * s, StartPeriod: 15 * s}, 215 * s},
		{"docker defaults", &container.HealthConfig{Test: []string{"CMD", "x"}}, 70 * s},
		{"fast probe keeps configured", &container.HealthConfig{Test: []string{"CMD", "x"}, Interval: 5 * s, Timeout: 3 * s}, 30 * s},
	}
	for _, tt := range tests {
		if got := healthWait(tt.hc, 30*s); got != tt.want {
			t.Errorf("%s: got %s, want %s", tt.name, got, tt.want)
		}
	}
}
