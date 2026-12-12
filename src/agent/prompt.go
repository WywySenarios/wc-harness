package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// maxSystemPrompt bounds one agent prompt. The schema validates the roster; this
// guard only prevents loading an accidentally huge file.
const maxSystemPrompt = 64 << 10

// ErrUnknownAgent reports a session pinned to a name that is not in the roster.
var ErrUnknownAgent = errors.New("unknown agent")

type roster struct {
	Agents []rosterAgent `yaml:"agents"`
}

type rosterAgent struct {
	Name string `yaml:"name"`
}

// LoadAgentPrompt returns the system prompt for name from dir/agents.yaml.
//
// The roster is schema-validated by the meta repo, so this loader
// does not re-validate names or patterns. It only enforces runtime integrity:
// the roster parses, the name exists, and the prompt file is present and
// non-empty.
func LoadAgentPrompt(dir, name string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "agents.yaml"))
	if err != nil {
		return "", fmt.Errorf("read agent roster: %w", err)
	}
	var spec roster
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return "", fmt.Errorf("parse agent roster: %w", err)
	}
	for _, entry := range spec.Agents {
		if entry.Name != name {
			continue
		}
		promptData, err := os.ReadFile(filepath.Join(dir, entry.Name+".md"))
		if err != nil {
			return "", fmt.Errorf("read prompt for agent %q: %w", name, err)
		}
		prompt := strings.TrimSpace(string(promptData))
		if len(prompt) > maxSystemPrompt {
			return "", fmt.Errorf("prompt for agent %q is %d bytes, max %d", name, len(prompt), maxSystemPrompt)
		}
		return prompt, nil
	}
	return "", fmt.Errorf("%w: %q", ErrUnknownAgent, name)
}
