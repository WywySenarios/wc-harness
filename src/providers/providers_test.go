package providers_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WywySenarios/wc-harness/src/providers"
)

const validProviders = `providers:
  - name: openai
    base_url: https://api.example.com/v1/chat/completions
    api_key: ex-key-a
  - name: other
    base_url: https://other.example.com/v1/
    api_key: ex-key-b
`

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func load(t *testing.T, content string) (*providers.Config, error) {
	t.Helper()
	return providers.Load(writeFile(t, t.TempDir(), "providers.yaml", content))
}

func TestLoadAndResolve(t *testing.T) {
	cfg, err := load(t, validProviders)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	selection, err := cfg.Resolve("openai/gpt-4o")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if selection.ID != "openai/gpt-4o" || selection.Provider != "openai" ||
		selection.Model != "gpt-4o" || selection.BaseURL != "https://api.example.com/v1" ||
		selection.APIKey != "ex-key-a" {
		t.Fatalf("selection = %+v", selection)
	}

	selection, err = cfg.Resolve("other/org/model")
	if err != nil {
		t.Fatalf("Resolve model with slash: %v", err)
	}
	if selection.Model != "org/model" || selection.BaseURL != "https://other.example.com/v1" {
		t.Fatalf("selection = %+v", selection)
	}
}

func TestResolveErrors(t *testing.T) {
	cfg, err := load(t, validProviders)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cases := []struct {
		name string
		id   string
		want string
	}{
		{name: "empty", id: "", want: "invalid model id"},
		{name: "no separator", id: "gpt-4o", want: "invalid model id"},
		{name: "empty provider", id: "/gpt-4o", want: "invalid model id"},
		{name: "empty model", id: "openai/", want: "invalid model id"},
		{name: "unknown provider", id: "missing/gpt-4o", want: "unknown provider"},
		{name: "too long", id: "openai/" + strings.Repeat("x", 256), want: "invalid model id"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := cfg.Resolve(tt.id)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Resolve(%q) = %v, want %q", tt.id, err, tt.want)
			}
		})
	}
}

func TestLoadErrors(t *testing.T) {
	if _, err := providers.Load(""); !errors.Is(err, providers.ErrMissingPath) {
		t.Fatalf("Load(empty path) = %v, want ErrMissingPath", err)
	}
	dir := t.TempDir()
	if _, err := providers.Load(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("Load(missing path) = nil, want error")
	}

	cases := map[string]string{
		"empty":            "providers: []\n",
		"duplicate":        "providers:\n  - name: a\n    base_url: https://x\n    api_key: k\n  - name: a\n    base_url: https://y\n    api_key: l\n",
		"bad name":         "providers:\n  - name: Bad Name\n    base_url: https://x\n    api_key: k\n",
		"missing base_url": "providers:\n  - name: a\n    api_key: k\n",
		"bad url":          "providers:\n  - name: a\n    base_url: ftp://x\n    api_key: k\n",
		"missing api_key":  "providers:\n  - name: a\n    base_url: https://x\n",
		"blank api_key":    "providers:\n  - name: a\n    base_url: https://x\n    api_key: '  '\n",
		"unknown field":    "providers:\n  - name: a\n    base_url: https://x\n    api_key: k\n    extra: y\n",
		"unknown top":      "providers: []\nmodels: []\n",
		"malformed syntax": "providers: [",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := load(t, content); err == nil {
				t.Fatal("Load = nil, want error")
			}
		})
	}
}
