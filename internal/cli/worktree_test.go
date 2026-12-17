package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/JGoterris/orbit/internal/config"
)

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// metaWorkspace is a folder that is a repository tracking only orbit.yaml, holding a nested repository (web) with an
// origin that has a develop branch.
func metaWorkspace(t *testing.T) (base, ws string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "t")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "t@t")
	}
	base, _ = filepath.EvalSymlinks(t.TempDir())
	origin, seed := filepath.Join(base, "web.git"), filepath.Join(base, "seed")
	gitT(t, base, "init", "-q", "--bare", "-b", "main", origin)
	gitT(t, base, "clone", "-q", origin, seed)
	os.WriteFile(filepath.Join(seed, ".gitignore"), []byte(".env\n"), 0o644)
	gitT(t, seed, "add", ".")
	gitT(t, seed, "commit", "-qm", "init")
	gitT(t, seed, "push", "-q", "origin", "main")
	gitT(t, seed, "push", "-q", "origin", "main:develop")

	ws = filepath.Join(base, "ws")
	os.MkdirAll(ws, 0o755)
	gitT(t, ws, "init", "-q", "-b", "main")
	gitT(t, ws, "clone", "-q", origin, "web")
	os.WriteFile(filepath.Join(ws, ".gitignore"), []byte("/*\n!/.gitignore\n!/orbit.yaml\n"), 0o644)
	os.WriteFile(filepath.Join(ws, "orbit.yaml"), []byte(`name: shop
worktrees:
  copy: [.env, web/.env]
  repos: [web]
  base: [develop, main]
  setup: ["echo done > setup.txt"]
services:
  web: { cmd: "sleep 30", port: auto }
`), 0o644)
	os.WriteFile(filepath.Join(ws, ".env"), []byte("TOP=1\n"), 0o644)
	os.WriteFile(filepath.Join(ws, "web", ".env"), []byte("W=1\n"), 0o644)
	gitT(t, ws, "add", ".")
	gitT(t, ws, "commit", "-qm", "meta")
	return base, ws
}

func TestWorktreeAddAndRemoveANestedStack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the setup command is POSIX")
	}
	base, ws := metaWorkspace(t)
	cfg, err := config.LoadConfig(config.LoadOptions{Dir: ws, ReadOnly: true, Env: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if code := RunWorktree(cfg, []string{"add", "feat-x"}, Options{}); code != 0 {
		t.Fatalf("add: exit %d", code)
	}
	copyRoot := filepath.Join(base, "ws.wt", "feat-x")
	for _, f := range []string{"orbit.yaml", ".env", "web/.env", "setup.txt", "web/.gitignore"} {
		if _, err := os.Stat(filepath.Join(copyRoot, f)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	if b := gitT(t, filepath.Join(copyRoot, "web"), "rev-parse", "--abbrev-ref", "HEAD"); b != "feat-x" {
		t.Fatalf("web branch = %q", b)
	}
	// the same name again is refused before anything is created
	if code := RunWorktree(cfg, []string{"add", "feat-x"}, Options{}); code == 0 {
		t.Fatal("a second add over an existing folder must fail")
	}
	if code := RunWorktree(cfg, []string{"ls"}, Options{}); code != 0 {
		t.Fatalf("ls: exit %d", code)
	}

	// the copied .env files and the nested repository do not count as changes; a new file does
	os.WriteFile(filepath.Join(copyRoot, "web", "new.txt"), []byte("x"), 0o644)
	if code := RunWorktree(cfg, []string{"rm", "feat-x"}, Options{}); code == 0 {
		t.Fatal("rm must refuse a worktree with changes")
	}
	if _, err := os.Stat(filepath.Join(copyRoot, "web", "new.txt")); err != nil {
		t.Fatal("nothing must be removed when rm refuses")
	}
	os.Remove(filepath.Join(copyRoot, "web", "new.txt"))
	os.Remove(filepath.Join(copyRoot, "setup.txt"))
	if code := RunWorktree(cfg, []string{"rm", "feat-x"}, Options{}); code != 0 {
		t.Fatalf("rm: exit %d", code)
	}
	if _, err := os.Stat(copyRoot); !os.IsNotExist(err) {
		t.Fatalf("the copy is still there: %v", err)
	}
	if gitT(t, filepath.Join(ws, "web"), "branch", "--list", "feat-x") == "" || gitT(t, ws, "branch", "--list", "feat-x") == "" {
		t.Fatal("the branches must be kept")
	}
	if code := RunWorktree(cfg, []string{"rm", "feat-y"}, Options{}); code == 0 {
		t.Fatal("rm of an unknown worktree must fail")
	}
}

func TestWorktreeNeedsARepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "orbit.yaml"), []byte("services: { a: x }\n"), 0o644)
	cfg, err := config.LoadConfig(config.LoadOptions{Dir: dir, ReadOnly: true, Env: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := layoutOf(cfg); err == nil || !strings.Contains(err.Error(), "is not in a git repository") {
		t.Fatalf("err = %v", err)
	}
	if code := RunWorktree(cfg, []string{"sync"}, Options{}); code == 0 {
		t.Fatal("sync outside a linked worktree must fail")
	}
}
