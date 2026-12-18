// Package providers loads LLM provider endpoints and resolves provider/model ids.
package providers

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

const maxSelectionLength = 255

var nameRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]{0,61}[a-z0-9])?$`)

var (
	ErrMissingPath    = errors.New("WC_LLM_PROVIDERS is required")
	ErrEmptyProviders = errors.New("providers config is empty")
)

// Provider is one OpenAI-compatible endpoint with its credential.
type Provider struct {
	Name    string `yaml:"name"`
	BaseURL string `yaml:"base_url"`
	APIKey  string `yaml:"api_key"`
}

// Config is the validated providers.yaml document.
type Config struct {
	Providers []Provider `yaml:"providers"`
	byName    map[string]int
}

// Selection is the provider and model resolved from a <provider>/<model> id.
type Selection struct {
	ID       string
	Provider string
	Model    string
	BaseURL  string
	APIKey   string
}

// Load reads and validates the providers config at path.
func Load(path string) (*Config, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrMissingPath
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read providers config: %w", err)
	}
	return Parse(data)
}

// Parse validates a providers.yaml document.
func Parse(data []byte) (*Config, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var cfg Config
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse providers config: %w", err)
	}
	if len(cfg.Providers) == 0 {
		return nil, ErrEmptyProviders
	}
	byName := make(map[string]int, len(cfg.Providers))
	for i := range cfg.Providers {
		provider := &cfg.Providers[i]
		provider.Name = strings.TrimSpace(provider.Name)
		provider.BaseURL = normalizeBaseURL(strings.TrimSpace(provider.BaseURL))
		provider.APIKey = strings.TrimSpace(provider.APIKey)

		if !nameRE.MatchString(provider.Name) {
			return nil, fmt.Errorf("provider entry %d: invalid name %q", i, provider.Name)
		}
		if _, exists := byName[provider.Name]; exists {
			return nil, fmt.Errorf("duplicate provider name: %q", provider.Name)
		}
		parsed, err := url.Parse(provider.BaseURL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return nil, fmt.Errorf("provider %q: base_url must be an absolute http(s) URL", provider.Name)
		}
		if provider.APIKey == "" {
			return nil, fmt.Errorf("provider %q: api_key is required", provider.Name)
		}
		byName[provider.Name] = i
	}
	cfg.byName = byName
	return &cfg, nil
}

// Resolve resolves a <provider>/<model> id without falling back to a default.
func (c *Config) Resolve(id string) (Selection, error) {
	if c == nil {
		return Selection{}, ErrEmptyProviders
	}
	raw := strings.TrimSpace(id)
	if len(raw) > maxSelectionLength {
		return Selection{}, fmt.Errorf("invalid model id: too long")
	}
	providerName, modelID, ok := strings.Cut(raw, "/")
	if !ok || providerName == "" || strings.TrimSpace(modelID) == "" {
		return Selection{}, fmt.Errorf("invalid model id: %q", raw)
	}
	modelID = strings.TrimSpace(modelID)
	index, ok := c.byName[providerName]
	if !ok {
		return Selection{}, fmt.Errorf("unknown provider: %q", providerName)
	}
	provider := c.Providers[index]
	return Selection{
		ID:       provider.Name + "/" + modelID,
		Provider: provider.Name,
		Model:    modelID,
		BaseURL:  provider.BaseURL,
		APIKey:   provider.APIKey,
	}, nil
}

func normalizeBaseURL(raw string) string {
	raw = strings.TrimRight(raw, "/")
	return strings.TrimSuffix(raw, "/chat/completions")
}
