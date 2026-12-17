package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNewMerges(t *testing.T) {
	base, err := New(nil, Tool{Name: "a", Parameters: json.RawMessage(`{"type":"object"}`)})
	if err != nil {
		t.Fatalf("New base: %v", err)
	}
	merged, err := New(base, Tool{Name: "b", Parameters: json.RawMessage(`{"type":"object"}`)})
	if err != nil {
		t.Fatalf("New merged: %v", err)
	}
	if merged.Len() != 2 {
		t.Fatalf("Len = %d, want 2", merged.Len())
	}
	if _, ok := merged.Lookup("a"); !ok {
		t.Fatal("a is missing")
	}
	if _, ok := merged.Lookup("b"); !ok {
		t.Fatal("b is missing")
	}
	if base.Len() != 1 {
		t.Fatalf("base was mutated: Len = %d", base.Len())
	}
}

func TestNewRejectsDuplicate(t *testing.T) {
	base, err := New(nil, Tool{Name: "a", Parameters: json.RawMessage(`{"type":"object"}`)})
	if err != nil {
		t.Fatalf("New base: %v", err)
	}
	if _, err := New(base, Tool{Name: "a"}); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("New duplicate error = %v, want ErrInvalidManifest", err)
	}
	if _, err := New(base, Tool{}); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("New empty error = %v, want ErrInvalidManifest", err)
	}
}

func TestRunExec(t *testing.T) {
	var (
		gotDir  string
		gotArgs string
	)
	tool := Tool{
		Name: "x",
		Exec: func(_ context.Context, dir, argsJSON string) (Result, error) {
			gotDir = dir
			gotArgs = argsJSON
			return Result{Stdout: argsJSON}, nil
		},
	}
	result, err := tool.Run(context.Background(), "/tmp/work", ` {"a":1} `)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if gotDir != "/tmp/work" {
		t.Fatalf("dir = %q", gotDir)
	}
	if gotArgs != `{"a":1}` {
		t.Fatalf("args = %q", gotArgs)
	}
	if result.Stdout != `{"a":1}` {
		t.Fatalf("stdout = %q", result.Stdout)
	}
}

func TestRunStagedBinary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "echo")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s' \"$1\"\n"), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	tool := Tool{Name: "echo", Path: path}
	result, err := tool.Run(context.Background(), dir, `{"a":1}`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.ExitCode != 0 || result.Stdout != `{"a":1}` {
		t.Fatalf("result = %+v", result)
	}
}

func TestRunRejectsInvalidArguments(t *testing.T) {
	tool := Tool{Name: "x", Exec: func(context.Context, string, string) (Result, error) {
		t.Fatal("Exec was called")
		return Result{}, nil
	}}
	for _, args := range []string{"", "[]", "null", "{", `{"a":1} trailing`} {
		if _, err := tool.Run(context.Background(), "", args); !errors.Is(err, ErrInvalidArguments) {
			t.Errorf("Run(%q) error = %v, want ErrInvalidArguments", args, err)
		}
	}
}

func TestCallIDContext(t *testing.T) {
	ctx := WithCallID(context.Background(), "ex-call")
	if got := CallIDFromContext(ctx); got != "ex-call" {
		t.Fatalf("CallIDFromContext = %q, want ex-call", got)
	}
	if got := CallIDFromContext(context.Background()); got != "" {
		t.Fatalf("CallIDFromContext(empty) = %q, want empty", got)
	}
}
