// Package registry wraps regclient for the lookups duller needs: listing
// tags, resolving digests and reading when an image was built.
package registry

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/regclient/regclient"
	"github.com/regclient/regclient/config"
	"github.com/regclient/regclient/types/manifest"
	"github.com/regclient/regclient/types/ref"
)

// createdAnnotation is the OCI annotation used when the config has no build time.
const createdAnnotation = "org.opencontainers.image.created"

// Build times before this are treated as unknown: reproducible builds often
// set them to the Unix epoch.
var minPlausible = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// Client looks up images for one platform.
type Client struct {
	rc       *regclient.RegClient
	platform string

	mu      sync.Mutex
	created map[string]time.Time // keyed by repo@digest
}

// New returns a client that reads credentials from the Docker config and
// selects images for platform (e.g. "linux/amd64").
func New(platform string, log *slog.Logger) *Client {
	return &Client{
		rc: regclient.New(
			regclient.WithDockerCreds(),
			regclient.WithDockerCerts(),
			regclient.WithUserAgent("duller"),
			regclient.WithSlog(log),
		),
		platform: platform,
		created:  map[string]time.Time{},
	}
}

// Tags lists every tag in repo.
func (c *Client) Tags(ctx context.Context, repo string) ([]string, error) {
	r, err := ref.New(repo)
	if err != nil {
		return nil, err
	}
	tl, err := c.rc.TagList(ctx, r)
	if err != nil {
		return nil, err
	}
	return tl.GetTags()
}

// Digest resolves ref to the digest of its top-level manifest (the index for
// multi-platform images), which is what Docker records in RepoDigests.
func (c *Client) Digest(ctx context.Context, s string) (string, error) {
	r, err := ref.New(s)
	if err != nil {
		return "", err
	}
	m, err := c.rc.ManifestHead(ctx, r, regclient.WithManifestRequireDigest())
	if err != nil {
		return "", err
	}
	return m.GetDescriptor().Digest.String(), nil
}

// Created returns when the image at s (repo@digest) was built for the client's
// platform, or the zero time if that is unknown.
func (c *Client) Created(ctx context.Context, s string) (time.Time, error) {
	c.mu.Lock()
	t, ok := c.created[s]
	c.mu.Unlock()
	if ok {
		return t, nil
	}

	r, err := ref.New(s)
	if err != nil {
		return time.Time{}, err
	}
	cfg, err := c.rc.ImageConfig(ctx, r, regclient.ImageWithPlatform(c.platform))
	if err != nil {
		return time.Time{}, fmt.Errorf("image config: %w", err)
	}
	if created := cfg.GetConfig().Created; created != nil && created.After(minPlausible) {
		t = *created
	} else {
		t, err = c.annotationCreated(ctx, r)
		if err != nil {
			return time.Time{}, err
		}
	}

	c.mu.Lock()
	c.created[s] = t
	c.mu.Unlock()
	return t, nil
}

func (c *Client) annotationCreated(ctx context.Context, r ref.Ref) (time.Time, error) {
	m, err := c.rc.ManifestGet(ctx, r)
	if err != nil {
		return time.Time{}, fmt.Errorf("manifest: %w", err)
	}
	a, ok := m.(manifest.Annotator)
	if !ok {
		return time.Time{}, nil
	}
	annotations, err := a.GetAnnotations()
	if err != nil {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, annotations[createdAnnotation])
	if err != nil || !t.After(minPlausible) {
		return time.Time{}, nil
	}
	return t, nil
}

// PullAuth returns the X-Registry-Auth credentials Docker needs to pull from
// registry, read from the Docker config. It returns empty values if none.
func PullAuth(registry string) (user, password string) {
	hosts, _ := config.DockerLoad()
	for i := range hosts {
		if hosts[i].Name == registry || hosts[i].Hostname == registry {
			cred := hosts[i].GetCred()
			return cred.User, cred.Password
		}
	}
	return "", ""
}
