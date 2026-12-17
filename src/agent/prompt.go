package agent

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

const (
	// maxSystemPrompt bounds one rendered system prompt. The schema validates
	// the roster; this guard only prevents loading accidentally huge files.
	maxSystemPrompt = 64 << 10
	// maxAgentsMD bounds the workspace AGENTS.md injected into the prompt.
	maxAgentsMD = 32 << 10
)

// systemPromptLayout is the single place that defines how the final system
// prompt is assembled. Prompt and AgentsMD are inserted verbatim as data; they
// are never parsed as templates.
const systemPromptLayout = `{{.Prompt}}{{if .AgentsMD}}

# Repository Instructions (AGENTS.md)

{{.AgentsMD}}{{end}}`

var systemPromptTemplate = template.Must(template.New("system-prompt").Parse(systemPromptLayout))

type systemPromptData struct {
	Prompt   string
	AgentsMD string
}

// ErrUnknownAgent reports a session pinned to a name that is not in the roster.
var ErrUnknownAgent = errors.New("unknown agent")

// ErrNotSubagent reports an agent that may not be invoked via the task tool.
var ErrNotSubagent = errors.New("agent is not available as a subagent")

type roster struct {
	Agents []rosterAgent `yaml:"agents"`
}

type rosterAgent struct {
	Name     string   `yaml:"name"`
	Prompt   []string `yaml:"prompt"`
	Subagent bool     `yaml:"subagent"`
	Primary  bool     `yaml:"primary"`
}

func readRoster(dir string) (roster, error) {
	data, err := os.ReadFile(filepath.Join(dir, "agents.yaml"))
	if err != nil {
		return roster{}, fmt.Errorf("read agent roster: %w", err)
	}
	var spec roster
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return roster{}, fmt.Errorf("parse agent roster: %w", err)
	}
	return spec, nil
}

// CheckSubagent verifies that name exists in the roster and is marked subagent: true.
func CheckSubagent(dir, name string) error {
	spec, err := readRoster(dir)
	if err != nil {
		return err
	}
	for _, entry := range spec.Agents {
		if entry.Name != name {
			continue
		}
		if !entry.Subagent {
			return fmt.Errorf("%w: %q", ErrNotSubagent, name)
		}
		return nil
	}
	return fmt.Errorf("%w: %q", ErrUnknownAgent, name)
}

// LoadAgentPrompt returns the composed system prompt for name from
// dir/agents.yaml.
//
// The roster is schema-validated by the meta repo, so this loader
// does not re-validate names or patterns. It only enforces runtime integrity:
// the roster parses, the name exists, and every listed prompt part is present,
// non-empty, and within bounds. Parts are plain Markdown joined with blank
// lines; no template expansion is applied.
func LoadAgentPrompt(dir, name string) (string, error) {
	spec, err := readRoster(dir)
	if err != nil {
		return "", err
	}
	for _, entry := range spec.Agents {
		if entry.Name != name {
			continue
		}
		if len(entry.Prompt) == 0 {
			return "", fmt.Errorf("agent %q has no prompt files", name)
		}
		parts := make([]string, 0, len(entry.Prompt))
		for _, file := range entry.Prompt {
			if !validPromptFile(file) {
				return "", fmt.Errorf("invalid prompt file %q for agent %q", file, name)
			}
			partData, err := readPromptFile(filepath.Join(dir, file), maxSystemPrompt)
			if err != nil {
				return "", fmt.Errorf("read prompt %q for agent %q: %w", file, name, err)
			}
			part := strings.TrimSpace(string(partData))
			if part == "" {
				return "", fmt.Errorf("prompt file %q for agent %q is empty", file, name)
			}
			parts = append(parts, part)
		}
		prompt := strings.Join(parts, "\n\n")
		if len(prompt) > maxSystemPrompt {
			return "", fmt.Errorf("prompt for agent %q is %d bytes, max %d", name, len(prompt), maxSystemPrompt)
		}
		return prompt, nil
	}
	return "", fmt.Errorf("%w: %q", ErrUnknownAgent, name)
}

// RenderSystemPrompt injects the workspace AGENTS.md into the composed agent
// prompt using systemPromptLayout. A missing or empty AGENTS.md omits the
// repository instructions section; any other read error fails the session.
func RenderSystemPrompt(agentPrompt, workspace string) (string, error) {
	agentsMD, err := readWorkspaceAgentsMD(workspace)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	if err := systemPromptTemplate.Execute(&out, systemPromptData{Prompt: agentPrompt, AgentsMD: agentsMD}); err != nil {
		return "", fmt.Errorf("render system prompt: %w", err)
	}
	prompt := out.String()
	if len(prompt) > maxSystemPrompt {
		return "", fmt.Errorf("system prompt is %d bytes, max %d", len(prompt), maxSystemPrompt)
	}
	return prompt, nil
}

func readWorkspaceAgentsMD(workspace string) (string, error) {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return "", fmt.Errorf("open workspace %s: %w", workspace, err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open("AGENTS.md")
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("open AGENTS.md: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("stat AGENTS.md: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("AGENTS.md is not a regular file")
	}
	data, err := readLimited(file, maxAgentsMD)
	if err != nil {
		return "", fmt.Errorf("read AGENTS.md: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

func validPromptFile(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return filepath.Base(name) == name && strings.HasSuffix(name, ".md")
}

func readPromptFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return readLimited(file, limit)
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file is larger than %d bytes", limit)
	}
	return data, nil
}
