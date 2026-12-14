package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JGoterris/orbit/internal/config"
)

func TestCommandMergesEnvFilesInlineEnvAndQuotesArgs(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")
	if err := os.WriteFile(envFile, []byte("FROM_FILE=1\nOVERRIDE=file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	task := &config.TaskConfig{
		Name:     "test",
		Cmd:      "go test ./...",
		Cwd:      dir,
		Env:      map[string]string{"OVERRIDE": "inline", "EXTRA": "yes"},
		EnvFiles: []config.EnvFileRef{{Path: envFile, Required: true}},
	}
	spec, err := Command(task, []string{"-run", "Test Foo"})
	if err != nil {
		t.Fatalf("Command failed: %v", err)
	}
	if spec.Cwd != dir {
		t.Fatalf("Cwd = %q, want %q", spec.Cwd, dir)
	}
	if spec.Env["FROM_FILE"] != "1" || spec.Env["OVERRIDE"] != "inline" || spec.Env["EXTRA"] != "yes" || spec.Env["ORBIT_TASK"] != "test" {
		t.Fatalf("Env = %#v", spec.Env)
	}
	if len(spec.Argv) == 0 || !strings.Contains(spec.Title, "go test ./...") || !strings.Contains(spec.Title, "Test Foo") {
		t.Fatalf("spec = %+v", spec)
	}
}

func TestCommandFailsOnMissingRequiredEnvFile(t *testing.T) {
	task := &config.TaskConfig{
		Name:     "migrate",
		Cmd:      "echo hi",
		Cwd:      t.TempDir(),
		EnvFiles: []config.EnvFileRef{{Path: filepath.Join(t.TempDir(), "missing.env"), Required: true}},
	}
	if _, err := Command(task, nil); err == nil {
		t.Fatal("expected error when required env_file is missing")
	}
}
