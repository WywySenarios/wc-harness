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
    prompt:
      - scribe.md
  - name: reviewer
    prompt:
      - reviewer.md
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

func TestLoadAgentPromptComposition(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agents.yaml", `agents:
  - name: scribe
    prompt:
      - shared.md
      - scribe.md
  - name: reviewer
    prompt:
      - shared.md
      - reviewer.md
`)
	writeFile(t, dir, "shared.md", "  shared {{ .NotExpanded }}  \n")
	writeFile(t, dir, "scribe.md", "\nscribe body\n")
	writeFile(t, dir, "reviewer.md", "reviewer body")

	got, err := agent.LoadAgentPrompt(dir, "scribe")
	if err != nil {
		t.Fatalf("LoadAgentPrompt(scribe): %v", err)
	}
	if want := "shared {{ .NotExpanded }}\n\nscribe body"; got != want {
		t.Errorf("scribe prompt = %q, want %q", got, want)
	}

	got, err = agent.LoadAgentPrompt(dir, "reviewer")
	if err != nil {
		t.Fatalf("LoadAgentPrompt(reviewer): %v", err)
	}
	if want := "shared {{ .NotExpanded }}\n\nreviewer body"; got != want {
		t.Errorf("reviewer prompt = %q, want %q", got, want)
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
	writeFile(t, dir, "agents.yaml", "agents:\n  - name: scribe\n    prompt:\n      - scribe.md\n")

	_, err := agent.LoadAgentPrompt(dir, "scribe")
	if err == nil || !strings.Contains(err.Error(), "read prompt") {
		t.Fatalf("LoadAgentPrompt = %v, want a read prompt error", err)
	}
}

func TestLoadAgentPromptNoPromptFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agents.yaml", "agents:\n  - name: scribe\n")

	_, err := agent.LoadAgentPrompt(dir, "scribe")
	if err == nil || !strings.Contains(err.Error(), "no prompt files") {
		t.Fatalf("LoadAgentPrompt = %v, want a no prompt files error", err)
	}
}

func TestLoadAgentPromptEmptyPart(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agents.yaml", "agents:\n  - name: scribe\n    prompt:\n      - scribe.md\n")
	writeFile(t, dir, "scribe.md", " \n\t\n")

	_, err := agent.LoadAgentPrompt(dir, "scribe")
	if err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Fatalf("LoadAgentPrompt = %v, want an empty prompt error", err)
	}
}

func TestLoadAgentPromptInvalidPath(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agents.yaml", "agents:\n  - name: scribe\n    prompt:\n      - ../scribe.md\n")

	_, err := agent.LoadAgentPrompt(dir, "scribe")
	if err == nil || !strings.Contains(err.Error(), "invalid prompt file") {
		t.Fatalf("LoadAgentPrompt = %v, want an invalid prompt file error", err)
	}
}

func TestLoadAgentPromptTooLarge(t *testing.T) {
	const limit = 64 << 10
	dir := t.TempDir()
	writeFile(t, dir, "agents.yaml", "agents:\n  - name: scribe\n    prompt:\n      - a.md\n      - b.md\n")
	part := strings.Repeat("a", limit/2+1)
	writeFile(t, dir, "a.md", part)
	writeFile(t, dir, "b.md", part)

	_, err := agent.LoadAgentPrompt(dir, "scribe")
	if err == nil || !strings.Contains(err.Error(), "max") {
		t.Fatalf("LoadAgentPrompt = %v, want a size error", err)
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

func TestRenderSystemPromptWithoutAgentsMD(t *testing.T) {
	got, err := agent.RenderSystemPrompt("agent prompt", t.TempDir())
	if err != nil {
		t.Fatalf("RenderSystemPrompt: %v", err)
	}
	if got != "agent prompt" {
		t.Errorf("prompt = %q, want %q", got, "agent prompt")
	}
}

func TestRenderSystemPromptWithAgentsMD(t *testing.T) {
	workspace := t.TempDir()
	writeFile(t, workspace, "AGENTS.md", "  follow {{ .Rules }}  \n")

	got, err := agent.RenderSystemPrompt("agent prompt", workspace)
	if err != nil {
		t.Fatalf("RenderSystemPrompt: %v", err)
	}
	want := "agent prompt\n\n# Repository Instructions (AGENTS.md)\n\nfollow {{ .Rules }}"
	if got != want {
		t.Errorf("prompt = %q, want %q", got, want)
	}
}

func TestRenderSystemPromptEmptyAgentsMD(t *testing.T) {
	workspace := t.TempDir()
	writeFile(t, workspace, "AGENTS.md", " \n\t\n")

	got, err := agent.RenderSystemPrompt("agent prompt", workspace)
	if err != nil {
		t.Fatalf("RenderSystemPrompt: %v", err)
	}
	if got != "agent prompt" {
		t.Errorf("prompt = %q, want %q", got, "agent prompt")
	}
}

func TestRenderSystemPromptOversizedAgentsMD(t *testing.T) {
	workspace := t.TempDir()
	writeFile(t, workspace, "AGENTS.md", strings.Repeat("a", 32<<10+1))

	_, err := agent.RenderSystemPrompt("agent prompt", workspace)
	if err == nil || !strings.Contains(err.Error(), "AGENTS.md") {
		t.Fatalf("RenderSystemPrompt = %v, want an AGENTS.md error", err)
	}
}

func TestRenderSystemPromptAgentsMDNotRegular(t *testing.T) {
	workspace := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, "AGENTS.md"), 0o755); err != nil {
		t.Fatalf("mkdir AGENTS.md: %v", err)
	}

	_, err := agent.RenderSystemPrompt("agent prompt", workspace)
	if err == nil || !strings.Contains(err.Error(), "AGENTS.md") {
		t.Fatalf("RenderSystemPrompt = %v, want an AGENTS.md error", err)
	}
}

func TestRenderSystemPromptRejectsEscapingSymlink(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	writeFile(t, outside, "secret.md", "outside secret\n")
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(workspace, "AGENTS.md")); err != nil {
		t.Skipf("symlink: %v", err)
	}

	_, err := agent.RenderSystemPrompt("agent prompt", workspace)
	if err == nil {
		t.Fatal("RenderSystemPrompt accepted an AGENTS.md symlink escaping the workspace")
	}
}

func TestRenderSystemPromptTooLarge(t *testing.T) {
	workspace := t.TempDir()
	writeFile(t, workspace, "AGENTS.md", "rule\n")
	agentPrompt := strings.Repeat("a", 64<<10)

	_, err := agent.RenderSystemPrompt(agentPrompt, workspace)
	if err == nil || !strings.Contains(err.Error(), "max") {
		t.Fatalf("RenderSystemPrompt = %v, want a size error", err)
	}
}

func TestCheckSubagent(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "agents.yaml", `agents:
  - name: reviewer
    subagent: true
    primary: true
    prompt:
      - reviewer.md
  - name: scribe
    subagent: false
    primary: true
    prompt:
      - scribe.md
`)
	if err := agent.CheckSubagent(dir, "reviewer"); err != nil {
		t.Fatalf("CheckSubagent(reviewer): %v", err)
	}
	if err := agent.CheckSubagent(dir, "scribe"); !errors.Is(err, agent.ErrNotSubagent) {
		t.Fatalf("CheckSubagent(scribe) = %v, want ErrNotSubagent", err)
	}
	if err := agent.CheckSubagent(dir, "ex-missing"); !errors.Is(err, agent.ErrUnknownAgent) {
		t.Fatalf("CheckSubagent(ex-missing) = %v, want ErrUnknownAgent", err)
	}
}
