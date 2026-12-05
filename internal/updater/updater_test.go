package updater

import "testing"

func TestSplitImage(t *testing.T) {
	tests := []struct {
		image, repo, tag string
		ok               bool
	}{
		{"postgres", "postgres", "latest", true},
		{"postgres:16", "postgres", "16", true},
		{"ghcr.io/org/app:v1.2.3", "ghcr.io/org/app", "v1.2.3", true},
		{"localhost:5000/app", "localhost:5000/app", "latest", true},
		{"localhost:5000/app:1.0", "localhost:5000/app", "1.0", true},
		{"postgres@sha256:abc", "", "", false},
		{"postgres:16@sha256:abc", "", "", false},
		{"sha256:abc", "", "", false},
	}
	for _, tt := range tests {
		repo, tag, ok := splitImage(tt.image)
		if repo != tt.repo || tag != tt.tag || ok != tt.ok {
			t.Errorf("splitImage(%q) = %q, %q, %v", tt.image, repo, tag, ok)
		}
	}
}
