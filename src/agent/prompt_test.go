package agent_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WywySenarios/wc-harness/src/agent"
)

const testRoster = `agents:
  - name: scribe
  - name: reviewer
`

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func TestLoadAgentPrompt(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agents.yaml", testRoster)
	writeFile(t, dir, "scribe.md", "ex-scribe\n")
	writeFile(t, dir, "reviewer.md", "ex-reviewer\n")

	got, err := agent.LoadAgentPrompt(dir, "reviewer")
	if err != nil {
		t.Fatalf("LoadAgentPrompt: %v", err)
	}
	if got != "ex-reviewer" {
		t.Errorf("prompt = %q, want ex-reviewer", got)
	}
}

func TestLoadAgentPromptUnknown(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agents.yaml", testRoster)
	writeFile(t, dir, "scribe.md", "ex-scribe\n")
	writeFile(t, dir, "reviewer.md", "ex-reviewer\n")

	_, err := agent.LoadAgentPrompt(dir, "ex-missing")
	if !errors.Is(err, agent.ErrUnknownAgent) {
		t.Fatalf("LoadAgentPrompt = %v, want ErrUnknownAgent", err)
	}
}

func TestLoadAgentPromptMissingFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agents.yaml", "agents:\n  - name: scribe\n")

	_, err := agent.LoadAgentPrompt(dir, "scribe")
	if err == nil || !strings.Contains(err.Error(), "read prompt") {
		t.Fatalf("LoadAgentPrompt = %v, want a read prompt error", err)
	}
}

func TestLoadAgentPromptMalformedRoster(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agents.yaml", "agents: [\n")

	_, err := agent.LoadAgentPrompt(dir, "scribe")
	if err == nil || !strings.Contains(err.Error(), "parse agent roster") {
		t.Fatalf("LoadAgentPrompt = %v, want a parse agent roster error", err)
	}
}

func TestLoadAgentPromptMissingRoster(t *testing.T) {
	_, err := agent.LoadAgentPrompt(t.TempDir(), "scribe")
	if err == nil || !strings.Contains(err.Error(), "read agent roster") {
		t.Fatalf("LoadAgentPrompt = %v, want a read agent roster error", err)
	}
}
