package git

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/JGoterris/orbit/internal/proc"
)

// Worktrees: what `orbit worktree add/ls/rm` needs from git. Every command runs non-interactively (Env), and the
// ones that change something go through do, so they land in the command log too.

// WorktreeInfo is one entry of `git worktree list`.
type WorktreeInfo struct {
	Path string
	// Branch is the short name of the branch checked out, "" when detached
	Branch string
	Head   string
	// Main is the main worktree (the first one git lists)
	Main bool
	Bare bool
}

// TopLevel is the top folder of the worktree that holds dir; "" when dir is in no repository.
func TopLevel(dir string) string {
	r := run(dir, []string{"rev-parse", "--show-toplevel"}, proc.Options{})
	if r.Code != 0 {
		return ""
	}
	return filepath.Clean(strings.TrimSpace(r.Stdout))
}

// ListWorktrees lists the worktrees of the repository of dir, the main one first.
func ListWorktrees(dir string) ([]WorktreeInfo, error) {
	r := run(dir, []string{"worktree", "list", "--porcelain"}, proc.Options{})
	if r.Code != 0 {
		return nil, errors.New(firstUseful(r))
	}
	return ParseWorktreeList(r.Stdout), nil
}

// ParseWorktreeList reads `git worktree list --porcelain`.
func ParseWorktreeList(out string) []WorktreeInfo {
	var list []WorktreeInfo
	var cur *WorktreeInfo
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "worktree":
			list = append(list, WorktreeInfo{Path: filepath.Clean(value), Main: len(list) == 0})
			cur = &list[len(list)-1]
		case "HEAD":
			if cur != nil {
				cur.Head = value
			}
		case "branch":
			if cur != nil {
				cur.Branch = strings.TrimPrefix(value, "refs/heads/")
			}
		case "bare":
			if cur != nil {
				cur.Bare = true
			}
		}
	}
	return list
}

func refExists(repo, ref string) bool {
	return run(repo, []string{"rev-parse", "--verify", "--quiet", ref + "^{commit}"}, proc.Options{}).Code == 0
}

// HasRemote is whether the repository has a remote with that name.
func HasRemote(repo, name string) bool {
	r := run(repo, []string{"remote"}, proc.Options{})
	for _, l := range strings.Split(r.Stdout, "\n") {
		if strings.TrimSpace(l) == name {
			return true
		}
	}
	return false
}

// FetchOrigin brings origin's branches up to date, so a new worktree can start from them. No origin is no error.
func FetchOrigin(repo string) OpResult {
	if !HasRemote(repo, "origin") {
		return OpResult{OK: true}
	}
	return do(repo, []string{"fetch", "origin", "--prune"}, proc.Options{Detached: true})
}

// AddWorktree makes a worktree of repo at path on branch, which is, in this order: the local branch, origin's
// (tracked), or a new branch from the first of bases that exists (origin's, then the local one), else origin's
// default branch, else repo's HEAD. how says which, for people.
func AddWorktree(repo, path, branch string, bases []string) (how string, err error) {
	if !safeGitArg(branch) || run(repo, []string{"check-ref-format", "--branch", branch}, proc.Options{}).Code != 0 {
		return "", fmt.Errorf("invalid branch name %q", branch)
	}
	var args []string
	switch {
	case refExists(repo, "refs/heads/"+branch):
		args, how = []string{"worktree", "add", path, branch}, "existing branch "+branch
	case refExists(repo, "refs/remotes/origin/"+branch):
		args, how = []string{"worktree", "add", "--track", "-b", branch, path, "origin/" + branch}, "tracking origin/"+branch
	default:
		from := ""
		for _, b := range bases {
			if !safeGitArg(b) {
				continue
			}
			if refExists(repo, "refs/remotes/origin/"+b) {
				from = "origin/" + b
				break
			}
			if refExists(repo, "refs/heads/"+b) {
				from = b
				break
			}
		}
		if from == "" && len(bases) == 0 {
			if r := run(repo, []string{"symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"}, proc.Options{}); r.Code == 0 {
				from = strings.TrimSpace(r.Stdout)
			}
		}
		if from == "" {
			if len(bases) > 0 {
				return "", fmt.Errorf("none of the base branches exists (%s)", strings.Join(bases, ", "))
			}
			from = "HEAD"
		}
		// --no-track: a branch made from origin/develop must not push to develop
		args, how = []string{"worktree", "add", "--no-track", "-b", branch, path, from}, "new branch "+branch+" from "+from
	}
	if res := do(repo, args, proc.Options{}); !res.OK {
		return "", errors.New(res.Message)
	}
	return how, nil
}

// Dirty lists the changes git would lose with the worktree at path: modified, staged and untracked files (ignored
// ones are not counted), as `git status --porcelain` shows them.
func Dirty(path string) ([]string, error) {
	r := run(path, []string{"status", "--porcelain", "--untracked-files=all"}, proc.Options{})
	if r.Code != 0 {
		return nil, errors.New(firstUseful(r))
	}
	var out []string
	for _, l := range strings.Split(r.Stdout, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, strings.TrimRight(l, "\r"))
		}
	}
	return out, nil
}

// Unpushed is how many commits of the worktree at path are on no remote: ahead of its upstream, or, without one,
// reachable from no remote branch. 0 when the repository has no remote at all (there is nowhere to push).
func Unpushed(path string) int {
	if strings.TrimSpace(run(path, []string{"remote"}, proc.Options{}).Stdout) == "" {
		return 0
	}
	args := []string{"rev-list", "--count", "@{upstream}..HEAD"}
	if run(path, []string{"rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"}, proc.Options{}).Code != 0 {
		args = []string{"rev-list", "--count", "HEAD", "--not", "--remotes"}
	}
	n, _ := strconv.Atoi(strings.TrimSpace(run(path, args, proc.Options{}).Stdout))
	return n
}

// RemoveWorktree removes the worktree of repo at path; force also removes one with changes. Its branch stays.
func RemoveWorktree(repo, path string, force bool) error {
	args := []string{"worktree", "remove", path}
	if force {
		args = []string{"worktree", "remove", "--force", path}
	}
	if res := do(repo, args, proc.Options{}); !res.OK {
		return errors.New(res.Message)
	}
	return nil
}
