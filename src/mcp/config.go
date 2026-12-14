// Package mcp connects the harness to remote MCP servers and exposes their tools through the tools package.
package mcp

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Transport names accepted by the config.
const (
	TransportStreamableHTTP = "streamable-http"
	TransportSSE            = "sse"
)

// Authorization schemes for token_env.
const (
	AuthBearer = "bearer"
	AuthRaw    = "raw"
)

const defaultTimeoutSeconds = 120

// Config is the MCP server list. It is empty when MCP is disabled.
type Config struct {
	Servers []Server `yaml:"servers"`
}

// Server is one MCP endpoint.
type Server struct {
	Name           string `yaml:"name"`
	URL            string `yaml:"url"`
	Transport      string `yaml:"transport"`
	TokenEnv       string `yaml:"token_env"`
	Auth           string `yaml:"auth"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
}

// Load reads the MCP server config. An empty path disables MCP.
//
// Runtime defaults (transport and timeout) are applied here.
func Load(path string) (*Config, error) {
	if path == "" {
		return &Config{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read mcp config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse mcp config: %w", err)
	}
	for i := range cfg.Servers {
		server := &cfg.Servers[i]
		if server.Transport == "" {
			server.Transport = TransportStreamableHTTP
		}
		if server.Auth == "" {
			server.Auth = AuthBearer
		}
		if server.TimeoutSeconds == 0 {
			server.TimeoutSeconds = defaultTimeoutSeconds
		}
	}
	return &cfg, nil
}

// timeout is the per-request deadline for this server.
func (s Server) timeout() time.Duration {
	return time.Duration(s.TimeoutSeconds) * time.Second
}

// authorization resolves the Authorization header value from token_env.
// A configured but empty env var is an error.
func (s Server) authorization() (string, error) {
	if s.TokenEnv == "" {
		return "", nil
	}
	token := os.Getenv(s.TokenEnv)
	if token == "" {
		return "", fmt.Errorf("token env %s is empty", s.TokenEnv)
	}
	switch s.Auth {
	case "", AuthBearer:
		return "Bearer " + token, nil
	case AuthRaw:
		return token, nil
	default:
		return "", fmt.Errorf("unknown mcp auth %q", s.Auth)
	}
}
