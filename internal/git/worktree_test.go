package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JGoterris/orbit/internal/proc"
)

func TestParseWorktreeList(t *testing.T) {
	out := "worktree /w/main\nHEAD abc\nbranch refs/heads/main\n\nworktree /w/feat\nHEAD def\nbranch refs/heads/feat/x\n\nworktree /w/det\nHEAD 123\ndetached\n\n"
	list := ParseWorktreeList(out)
	if len(list) != 3 || !list[0].Main || list[1].Main || list[1].Branch != "feat/x" || list[2].Branch != "" || list[2].Head != "123" {
		t.Fatalf("list = %+v", list)
	}
	if got := ParseWorktreeList("worktree /r.git\nbare\n"); len(got) != 1 || !got[0].Bare {
		t.Fatalf("bare = %+v", got)
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestAddWorktreeResolvesTheBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	base := t.TempDir()
	origin, repo := filepath.Join(base, "origin.git"), filepath.Join(base, "repo")
	gitIn(t, base, "init", "-q", "--bare", "-b", "main", origin)
	gitIn(t, base, "clone", "-q", origin, repo)
	os.WriteFile(filepath.Join(repo, "a"), []byte("a"), 0o644)
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-qm", "a")
	gitIn(t, repo, "push", "-q", "origin", "main")
	gitIn(t, repo, "branch", "develop")
	gitIn(t, repo, "push", "-q", "origin", "develop")
	gitIn(t, repo, "branch", "local")
	gitIn(t, repo, "branch", "-D", "develop")
	if res := FetchOrigin(repo); !res.OK {
		t.Fatal(res.Message)
	}

	for _, tc := range []struct {
		branch string
		bases  []string
		how    string
	}{
		{"local", nil, "existing branch local"},
		{"develop", nil, "tracking origin/develop"},
		{"new1", []string{"nope", "develop"}, "new branch new1 from origin/develop"},
		{"new2", nil, "new branch new2 from origin/main"},
	} {
		how, err := AddWorktree(repo, filepath.Join(base, tc.branch), tc.branch, tc.bases)
		if err != nil || how != tc.how {
			t.Fatalf("%s: how = %q, err = %v", tc.branch, how, err)
		}
	}
	if _, err := AddWorktree(repo, filepath.Join(base, "x"), "x", []string{"nope"}); err == nil || !strings.Contains(err.Error(), "none of the base branches") {
		t.Fatalf("err = %v", err)
	}
	if _, err := AddWorktree(repo, filepath.Join(base, "y"), "-y", nil); err == nil {
		t.Fatal("a branch that looks like an option must be refused")
	}
	// a branch made from origin/develop does not push to develop
	if r := run(repo, []string{"rev-parse", "--abbrev-ref", "new1@{upstream}"}, proc.Options{}); r.Code == 0 {
		t.Fatalf("new1 tracks %q", r.Stdout)
	}
	if r := run(repo, []string{"rev-parse", "--abbrev-ref", "develop@{upstream}"}, proc.Options{}); strings.TrimSpace(r.Stdout) != "origin/develop" {
		t.Fatalf("develop tracks %q", r.Stdout)
	}

	wt := filepath.Join(base, "new2")
	if d, _ := Dirty(wt); len(d) != 0 || Unpushed(wt) != 0 {
		t.Fatalf("a fresh worktree is clean: %v, %d", d, Unpushed(wt))
	}
	os.WriteFile(filepath.Join(wt, "b"), []byte("b"), 0o644)
	if d, _ := Dirty(wt); len(d) != 1 || d[0] != "?? b" {
		t.Fatalf("dirty = %q", d)
	}
	gitIn(t, wt, "add", ".")
	gitIn(t, wt, "commit", "-qm", "b")
	if n := Unpushed(wt); n != 1 {
		t.Fatalf("unpushed = %d", n)
	}
	list, err := ListWorktrees(repo)
	if err != nil || len(list) != 5 || !list[0].Main {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if err := RemoveWorktree(repo, wt, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("still there: %v", err)
	}
	if gitIn(t, repo, "branch", "--list", "new2") == "" {
		t.Fatal("the branch must be kept")
	}
}
