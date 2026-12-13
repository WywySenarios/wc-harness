// Package config resolves the harness settings from a dotenv file and the process environment.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Config struct {
	BaseURL          string
	Model            string
	APIKey           string
	ReasoningEffort  string
	DatabaseHost     string
	DatabasePort     uint16
	DatabaseName     string
	DatabaseUser     string
	DatabasePassword string
	// OTelEndpoint is the OTLP/HTTP collector endpoint. Empty disables
	// telemetry, which is the default for local runs without a collector.
	OTelEndpoint string
	// LogDir is where wc-log writes its JSONL fallback. It must be writable;
	// the pod points it at the /tmp emptyDir.
	LogDir string
}

// @TODO remove: POC fail-closed; target is graceful degradation. A database
// outage must not kill an in-flight run.
var requiredKeys = []string{
	"WC_LLM_BASE_URL",
	"WC_LLM_MODEL",
	"WC_LLM_API_KEY",
	"DATABASE_HOST",
	"DATABASE_PORT",
	"DATABASE_NAME",
	"DATABASE_APP_USERNAME",
	"DATABASE_APP_PASSWORD",
}

var (
	ErrMissingKeys         = errors.New("missing required key(s)")
	ErrInvalidBaseURL      = errors.New("WC_LLM_BASE_URL must be an absolute http(s) URL")
	ErrInvalidDatabasePort = errors.New("DATABASE_PORT must be an integer between 1 and 65535")
	ErrInvalidDotenv       = errors.New("invalid dotenv")
)

// Load the configuration.
func Load(path string) (Config, error) {
	fileValues, err := parseFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return Config{}, err
		}
		fileValues = map[string]string{}
	}

	get := func(key string) string {
		if value := os.Getenv(key); value != "" {
			return value
		}
		return fileValues[key]
	}

	var missing []string
	for _, key := range requiredKeys {
		if get(key) == "" {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("%w: %s (checked %s and the environment)", ErrMissingKeys, strings.Join(missing, ", "), path)
	}

	baseURL := strings.TrimRight(get("WC_LLM_BASE_URL"), "/")
	// Accept the full chat-completions endpoint as well as the API base.
	baseURL = strings.TrimSuffix(baseURL, "/chat/completions")
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return Config{}, ErrInvalidBaseURL
	}

	port, err := strconv.Atoi(get("DATABASE_PORT"))
	if err != nil || port < 1 || port > 65535 {
		return Config{}, ErrInvalidDatabasePort
	}

	logDir := get("WC_LOG_DIR")
	if logDir == "" {
		logDir = filepath.Join(os.TempDir(), "wc-logs")
	}

	return Config{
		BaseURL:          baseURL,
		Model:            get("WC_LLM_MODEL"),
		APIKey:           get("WC_LLM_API_KEY"),
		ReasoningEffort:  get("WC_LLM_REASONING_EFFORT"),
		DatabaseHost:     get("DATABASE_HOST"),
		DatabasePort:     uint16(port),
		DatabaseName:     get("DATABASE_NAME"),
		DatabaseUser:     get("DATABASE_APP_USERNAME"),
		DatabasePassword: get("DATABASE_APP_PASSWORD"),
		OTelEndpoint:     get("WC_OTEL_ENDPOINT"),
		LogDir:           logDir,
	}, nil
}

// parseFile reads KEY=VALUE lines. Blank lines and # comments are ignored;
// values are not interpolated and inline comments are not stripped.
func parseFile(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read dotenv: %w", err)
	}
	// Best effort: the file is read completely before it is closed.
	defer func() { _ = file.Close() }()

	values := make(map[string]string)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 4096), 64*1024)

	for lineNo := 1; scanner.Scan(); lineNo++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")

		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%w: %s:%d: expected KEY=VALUE", ErrInvalidDotenv, path, lineNo)
		}
		key = strings.TrimSpace(key)
		if key == "" || strings.ContainsAny(key, " \t") {
			return nil, fmt.Errorf("%w: %s:%d: invalid key", ErrInvalidDotenv, path, lineNo)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 {
			if first, last := value[0], value[len(value)-1]; (first == '"' && last == '"') || (first == '\'' && last == '\'') {
				value = value[1 : len(value)-1]
			}
		}
		values[key] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read dotenv: %w", err)
	}
	return values, nil
}
