//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/JGoterris/orbit/internal/config"
)

// A kill that reaches orbit alone must stop the task too, and orbit reports it the way a shell would.
func TestRunTaskForwardsTerminationToTheTask(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.OrbitConfig{Root: dir, Tasks: map[string]*config.TaskConfig{
		"slow": {Name: "slow", Cmd: "sleep 30", Cwd: dir, Env: map[string]string{}},
	}}
	go func() {
		time.Sleep(300 * time.Millisecond)
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
	}()
	done := make(chan int, 1)
	go func() { done <- RunTask(cfg, "slow", nil) }()
	select {
	case code := <-done:
		if code != 128+int(syscall.SIGTERM) {
			t.Fatalf("exit code = %d, want %d", code, 128+int(syscall.SIGTERM))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the task was not stopped")
	}
}

// `orbit console <svc> -- cmd` runs the command in the service's cwd and env, and its exit code is orbit's.
func TestConsoleRunsACommandInTheServiceEnv(t *testing.T) {
	cfg := envProject(t)
	out := filepath.Join(t.TempDir(), "out")
	code := RunConsole(cfg, "api", []string{"sh", "-c", `echo "$PWD $API_TOKEN $PORT $ORBIT_SERVICE" > "$0"; exit 3`, out})
	if code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
	b, _ := os.ReadFile(out)
	// the shell may print the cwd with its symlinks resolved (/var → /private/var on macOS)
	root, err := filepath.EvalSymlinks(cfg.Root)
	if err != nil {
		t.Fatal(err)
	}
	if want, wantResolved := cfg.Root+" s3cret 4000 api\n", root+" s3cret 4000 api\n"; string(b) != want && string(b) != wantResolved {
		t.Fatalf("output = %q, want %q", b, wantResolved)
	}
}
