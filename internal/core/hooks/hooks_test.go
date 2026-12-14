package hooks

import (
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/logs"
)

func TestRunExecutesHooksInOrderWithEnvAndTracking(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell assertions")
	}
	dir := t.TempDir()
	var (
		mu      sync.Mutex
		lines   []string
		tracked []int
	)
	exitCode := 42
	res := Run(PostStop, []config.Hook{
		{Cmd: `echo "$ORBIT_SERVICE:$ORBIT_HOOK:$ORBIT_EXIT_CODE:$CUSTOM"`, Timeout: 5000},
		{Cmd: `echo second`, Timeout: 5000},
	}, Context{
		Service:  "api",
		Cwd:      dir,
		Env:      map[string]string{"CUSTOM": "ok"},
		ExitCode: &exitCode,
		Log: func(_ logs.Stream, text string) {
			mu.Lock()
			lines = append(lines, text)
			mu.Unlock()
		},
		Track: func(pid int) {
			mu.Lock()
			tracked = append(tracked, pid)
			mu.Unlock()
		},
	})
	if !res.OK || res.Error != "" {
		t.Fatalf("Run = %+v, want OK", res)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "api:post_stop:42:ok") || !strings.Contains(joined, "second") {
		t.Fatalf("logs = %q", joined)
	}
	if len(tracked) != 4 || tracked[0] <= 0 || tracked[1] != 0 || tracked[2] <= 0 || tracked[3] != 0 {
		t.Fatalf("tracked pids = %v, want [>0, 0, >0, 0]", tracked)
	}
}

func TestRunStopsAtFirstFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell assertions")
	}
	var lines []string
	res := Run(PreStart, []config.Hook{
		{Cmd: "exit 7", Timeout: 5000},
		{Cmd: "echo should-not-run", Timeout: 5000},
	}, Context{
		Service: "api",
		Cwd:     t.TempDir(),
		Log:     func(_ logs.Stream, text string) { lines = append(lines, text) },
	})
	if res.OK || !strings.Contains(res.Error, "exit 7") {
		t.Fatalf("Run = %+v, want exit 7 error", res)
	}
	if strings.Contains(strings.Join(lines, "\n"), "should-not-run") {
		t.Fatalf("second hook should not have run: %v", lines)
	}
}

func TestRunTimesOutAndKillsProcessTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell assertions")
	}
	var lines []string
	res := Run(PreStart, []config.Hook{
		{Cmd: "sleep 30", Timeout: 150},
	}, Context{
		Service: "api",
		Cwd:     t.TempDir(),
		Log:     func(_ logs.Stream, text string) { lines = append(lines, text) },
	})
	if res.OK || !strings.Contains(res.Error, "timed out") {
		t.Fatalf("Run = %+v, want timeout error", res)
	}
}

func TestRunEmptyHooksSucceeds(t *testing.T) {
	res := Run(PostStart, nil, Context{
		Service: "api",
		Cwd:     t.TempDir(),
		Log:     func(logs.Stream, string) {},
	})
	if !res.OK {
		t.Fatalf("empty Run = %+v, want OK", res)
	}
}
