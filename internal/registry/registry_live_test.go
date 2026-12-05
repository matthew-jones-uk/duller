package registry

import (
	"context"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestLive talks to Docker Hub. Run with DULLER_LIVE_TEST=1.
func TestLive(t *testing.T) {
	if os.Getenv("DULLER_LIVE_TEST") == "" {
		t.Skip("set DULLER_LIVE_TEST=1 to run against Docker Hub")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := New("linux/amd64", slog.New(slog.NewTextHandler(io.Discard, nil)))

	tags, err := c.Tags(ctx, "library/alpine")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(tags, "3.20") {
		t.Fatalf("expected tag 3.20 among %d tags", len(tags))
	}

	d, err := c.Digest(ctx, "alpine:3.20")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(d, "sha256:") {
		t.Fatalf("digest = %q", d)
	}

	created, err := c.Created(ctx, "alpine@"+d)
	if err != nil {
		t.Fatal(err)
	}
	if created.IsZero() || created.After(time.Now()) {
		t.Fatalf("created = %s", created)
	}
	t.Logf("alpine:3.20 = %s, built %s", d, created)
}
