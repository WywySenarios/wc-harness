package projects_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WywySenarios/wc-harness/src/projects"
)

func writeRoster(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "projects.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write projects.yaml: %v", err)
	}
	return dir
}

func TestLoadResolve(t *testing.T) {
	dir := writeRoster(t, `projects:
  - name: wc
    description: Platform.
    root: /home/eric/src/wc
  - name: fixture
    description: Fixture.
    root: /nonexistent/fixture
`)

	roster, err := projects.Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got, err := roster.Resolve("wc")
	if err != nil {
		t.Fatalf("Resolve(wc): %v", err)
	}
	if got != "/home/eric/src/wc" {
		t.Errorf("wc root = %q, want /home/eric/src/wc", got)
	}
	// Host paths are not visible in the harness pod, so a missing directory
	// must not fail resolution.
	if got, err = roster.Resolve("fixture"); err != nil || got != "/nonexistent/fixture" {
		t.Errorf("Resolve(fixture) = %q/%v, want /nonexistent/fixture", got, err)
	}
}

func TestResolveUnknown(t *testing.T) {
	dir := writeRoster(t, "projects:\n  - name: wc\n    root: /home/eric/src/wc\n")
	roster, err := projects.Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	_, err = roster.Resolve("missing")
	if !errors.Is(err, projects.ErrUnknownProject) {
		t.Fatalf("Resolve(missing) = %v, want ErrUnknownProject", err)
	}
}

func TestLoadRejectsInvalidRosters(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		match string
	}{
		{"malformed yaml", "projects: [", "parse project roster"},
		{"empty roster", "projects: []", "empty"},
		{"empty name", "projects:\n  - name: \"\"\n    root: /home/eric/src/wc\n", "empty name"},
		{"duplicate name", "projects:\n  - name: wc\n    root: /a\n  - name: wc\n    root: /b\n", "duplicate project name"},
		{"empty root", "projects:\n  - name: wc\n    root: \"\"\n", "invalid root"},
		{"relative root", "projects:\n  - name: wc\n    root: relative/path\n", "invalid root"},
		{"unclean root", "projects:\n  - name: wc\n    root: /home/eric/src/wc/\n", "invalid root"},
		{"nul root", "projects:\n  - name: wc\n    root: \"/home/\\0wc\"\n", "invalid root"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := projects.Load(writeRoster(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.match) {
				t.Fatalf("Load = %v, want an error containing %q", err, tc.match)
			}
		})
	}
}

func TestLoadMissingRoster(t *testing.T) {
	_, err := projects.Load(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "read project roster") {
		t.Fatalf("Load = %v, want a read project roster error", err)
	}
}
