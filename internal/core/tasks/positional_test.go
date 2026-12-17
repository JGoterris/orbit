package tasks

import (
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/JGoterris/orbit/internal/config"
)

func TestPositionalArgsReachTheScript(t *testing.T) {
	task := &config.TaskConfig{
		Name:           "worktree",
		Cmd:            "crear() {\n  echo \"name=$1 branch=$2 all=$# zero=$0\"\n}\ncrear \"$@\"\n",
		Cwd:            t.TempDir(),
		Shell:          "sh",
		PositionalArgs: true,
	}
	spec, err := positional(task, []string{"feat x", "it's"}, map[string]string{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"sh", "-c", task.Cmd, "worktree", "feat x", "it's"}; !slices.Equal(spec.Argv, want) {
		t.Fatalf("argv = %q", spec.Argv)
	}
	if !strings.Contains(spec.Title, `'feat x'`) {
		t.Fatalf("title = %q", spec.Title)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	out, err := exec.Command(spec.Argv[0], spec.Argv[1:]...).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "name=feat x branch=it's all=2 zero=worktree" {
		t.Fatalf("output = %q", got)
	}
}

func TestPositionalArgsNeedAPosixShell(t *testing.T) {
	for _, tc := range []struct {
		shell string
		win   bool
	}{{"", true}, {"cmd.exe", false}, {`C:\Program Files\PowerShell\7\pwsh.exe`, true}} {
		task := &config.TaskConfig{Name: "t", Cmd: "x", Shell: tc.shell, PositionalArgs: true}
		if _, err := positional(task, nil, map[string]string{}, tc.win); err == nil || !strings.Contains(err.Error(), "POSIX shell") {
			t.Fatalf("%+v: err = %v", tc, err)
		}
	}
	task := &config.TaskConfig{Name: "t", Cmd: "x", Shell: `C:\Program Files\Git\bin\bash.exe`, PositionalArgs: true}
	if _, err := positional(task, nil, map[string]string{}, true); err != nil {
		t.Fatalf("bash on Windows: %v", err)
	}
}
