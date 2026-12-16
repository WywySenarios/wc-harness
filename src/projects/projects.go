// Package projects resolves project names to host project roots.
package projects

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// ErrUnknownProject reports a session pinned to a name that is not in the roster.
var ErrUnknownProject = errors.New("unknown project")

type roster struct {
	Projects []rosterProject `yaml:"projects"`
}

type rosterProject struct {
	Name string `yaml:"name"`
	Root string `yaml:"root"`
}

// Roster is a validated name -> absolute host root map.
type Roster struct {
	roots map[string]string
}

// Load reads and validates dir/projects.yaml.
//
// The roster is schema-validated by a dedicated test.
// As a result, invalid schemas are considered UB.
func Load(dir string) (*Roster, error) {
	data, err := os.ReadFile(filepath.Join(dir, "projects.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read project roster: %w", err)
	}
	var spec roster
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("parse project roster: %w", err)
	}
	if len(spec.Projects) == 0 {
		return nil, fmt.Errorf("project roster is empty")
	}
	roots := make(map[string]string, len(spec.Projects))
	for _, entry := range spec.Projects {
		if strings.TrimSpace(entry.Name) == "" {
			return nil, fmt.Errorf("project roster contains an empty name")
		}
		if _, exists := roots[entry.Name]; exists {
			return nil, fmt.Errorf("duplicate project name %q", entry.Name)
		}
		if !validRoot(entry.Root) {
			return nil, fmt.Errorf("project %q has an invalid root %q", entry.Name, entry.Root)
		}
		roots[entry.Name] = entry.Root
	}
	return &Roster{roots: roots}, nil
}

// Resolve returns the host root for name.
func (r *Roster) Resolve(name string) (string, error) {
	root, ok := r.roots[name]
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrUnknownProject, name)
	}
	return root, nil
}

func validRoot(root string) bool {
	return root != "" &&
		!strings.ContainsRune(root, '\x00') &&
		filepath.IsAbs(root) &&
		filepath.Clean(root) == root
}
