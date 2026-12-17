package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/git"
	"github.com/JGoterris/orbit/internal/ipc"
	"github.com/JGoterris/orbit/internal/platform"
	"github.com/JGoterris/orbit/internal/proc"
)

// `orbit worktree add|ls|rm|sync`: copies of the project in linked git worktrees, nested repositories
// (`worktrees.repos`) included.

const worktreeUsage = "usage: orbit worktree add <name> [--branch <branch>] [--path <path>] | ls | rm <name> [--force] | sync"

// RunWorktree is `orbit worktree …`.
func RunWorktree(cfg *config.OrbitConfig, args []string, opts Options) int {
	action, rest := args[0], args[1:]
	need := func(n int) bool {
		if len(rest) != n {
			errorln(worktreeUsage)
			return false
		}
		return true
	}
	switch action {
	case "add":
		if !need(1) {
			return 1
		}
		return worktreeAdd(cfg, rest[0], opts)
	case "ls", "list":
		if !need(0) {
			return 1
		}
		return worktreeList(cfg)
	case "rm", "remove":
		if !need(1) {
			return 1
		}
		return worktreeRemove(cfg, rest[0], opts.Force)
	case "sync":
		if !need(0) {
			return 1
		}
		return worktreeSync(cfg)
	}
	errorln(fmt.Sprintf("unknown worktree action %q (%s)", action, worktreeUsage))
	return 1
}

// worktreeLayout is where the copies of a project live.
type worktreeLayout struct {
	settings *config.WorktreeSettings
	// mainRoot is the folder of orbit.yaml in the main worktree
	mainRoot string
	// top is the top folder of the repository that holds orbit.yaml, in the main worktree
	top string
	// rel is mainRoot relative to top: where orbit.yaml is inside each copy
	rel string
}

func layoutOf(cfg *config.OrbitConfig) (worktreeLayout, error) {
	l := worktreeLayout{settings: cfg.Worktrees, mainRoot: cfg.Root}
	if l.settings == nil {
		l.settings = &config.WorktreeSettings{}
	}
	if cfg.File == "" {
		return l, errors.New("`orbit worktree` needs an orbit.yaml")
	}
	if cfg.Worktree != nil {
		if cfg.Worktree.MainRoot == "" {
			return l, errors.New("the repository is bare: it has no main worktree to make copies from")
		}
		l.mainRoot = cfg.Worktree.MainRoot
	}
	l.top = git.TopLevel(l.mainRoot)
	if l.top == "" {
		return l, fmt.Errorf("%s is not in a git repository: for a folder that holds several repositories, make it a repository that tracks orbit.yaml and list the others in `worktrees.repos` (see docs/configuration.md#git-worktrees)", l.mainRoot)
	}
	rel, err := filepath.Rel(l.top, l.mainRoot)
	if err != nil {
		return l, err
	}
	l.rel = rel
	return l, nil
}

// dir is the folder the copies go to by default.
func (l worktreeLayout) dir() string {
	if l.settings.Dir != "" {
		if filepath.IsAbs(l.settings.Dir) {
			return filepath.Clean(l.settings.Dir)
		}
		return filepath.Join(l.mainRoot, l.settings.Dir)
	}
	return filepath.Join(filepath.Dir(l.top), filepath.Base(l.top)+".wt")
}

// rootIn is the folder of orbit.yaml in the copy whose worktree is at top.
func (l worktreeLayout) rootIn(top string) string { return filepath.Join(top, l.rel) }

func validWorktreeName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.HasPrefix(name, "-") &&
		!strings.ContainsAny(name, "/\\:*?\"<>|\x00\r\n\t ")
}

func emptyOrMissing(path string) bool {
	entries, err := os.ReadDir(path)
	return os.IsNotExist(err) || err == nil && len(entries) == 0
}

func worktreeAdd(cfg *config.OrbitConfig, name string, opts Options) int {
	if !validWorktreeName(name) {
		errorln(fmt.Sprintf("invalid worktree name %q (letters, digits, - _ and .; no spaces or slashes)", name))
		return 1
	}
	l, err := layoutOf(cfg)
	if err != nil {
		errorln(err.Error())
		return 1
	}
	branch := opts.Branch
	if branch == "" {
		branch = name
	}
	path := filepath.Join(l.dir(), name)
	if opts.Path != "" {
		if path, err = filepath.Abs(opts.Path); err != nil {
			errorln(err.Error())
			return 1
		}
	}
	if !emptyOrMissing(path) {
		errorln(path + " already exists and is not empty")
		return 1
	}
	// every nested repository must be one before anything is created
	for _, r := range l.settings.Repos {
		if src := filepath.Join(l.mainRoot, r); git.TopLevel(src) != filepath.Clean(src) {
			errorln(fmt.Sprintf("worktrees.repos: %s is not the top folder of a git repository", r))
			return 1
		}
	}

	var created []string
	failed := func(msg string) int {
		errorln(msg)
		if len(created) > 0 {
			fmt.Fprintln(os.Stderr, dim("created so far (nothing was undone): "+strings.Join(created, ", ")))
			fmt.Fprintln(os.Stderr, dim(fmt.Sprintf("fix it and finish by hand, or remove them with `orbit worktree rm %s --force`", name)))
		}
		return 1
	}
	add := func(label, repo, dest string) bool {
		if res := git.FetchOrigin(repo); !res.OK {
			fmt.Fprintf(os.Stderr, "%s %s: could not fetch origin (%s): using what is known locally\n", yellow("⚠"), label, res.Message)
		}
		how, err := git.AddWorktree(repo, dest, branch, l.settings.Base)
		if err != nil {
			failed(fmt.Sprintf("%s: %v", label, err))
			return false
		}
		created = append(created, dest)
		fmt.Printf("%s %s %s\n", green("⎇"), bold(label), dim(how))
		return true
	}

	if !add(filepath.Base(l.top), l.top, path) {
		return 1
	}
	root := l.rootIn(path)
	for _, r := range l.settings.Repos {
		dest := filepath.Join(root, filepath.FromSlash(r))
		if !emptyOrMissing(dest) {
			return failed(fmt.Sprintf("%s: %s already exists in the copy and is not empty (is the folder tracked by the main repository? it should be ignored there)", r, dest))
		}
		if !add(r, filepath.Join(l.mainRoot, filepath.FromSlash(r)), dest) {
			return 1
		}
	}

	// only now that every repository is in place: a copied file would otherwise create a nested repository's folder
	if copied := l.settings.CopyWorktreeFiles(l.mainRoot, root); len(copied) > 0 {
		fmt.Println(dim("copied " + strings.Join(copied, ", ") + " from the main worktree (worktrees.copy)"))
	}
	if _, err := os.Stat(filepath.Join(root, filepath.Base(cfg.File))); err != nil {
		fmt.Fprintf(os.Stderr, "%s %s is not on branch %s, so the copy has none: commit it, or list it in worktrees.copy\n", yellow("⚠"), filepath.Base(cfg.File), branch)
	}

	for i, cmd := range l.settings.Setup {
		fmt.Println(dim("» " + cmd))
		if code := runSetup(cmd, root, name); code != 0 {
			return failed(fmt.Sprintf("worktrees.setup[%d] failed (exit code %d): %s", i, code, cmd))
		}
	}

	fmt.Printf("%s %s ready in %s\n", green("✓"), bold(name), root)
	fmt.Println(dim("  cd " + shellQuote(root) + " && orbit"))
	return 0
}

// runSetup runs a `worktrees.setup` command in the new copy, on this terminal.
func runSetup(cmd, root, name string) int {
	argv, verbatim := platform.ShellCommand(cmd, "", platform.IsWindows)
	c := exec.Command(argv[0], argv[1:]...)
	c.Dir = root
	c.Env = proc.EnvList(map[string]string{"ORBIT_WORKTREE": name, "ORBIT_WORKTREE_ROOT": root})
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if verbatim {
		platform.SetVerbatimArgs(c, argv)
	}
	if err := c.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() > 0 {
			return ee.ExitCode()
		}
		return 1
	}
	return 0
}

func shellQuote(s string) string {
	if !strings.ContainsAny(s, " '\"$`\\!*?&;|<>()[]{}#~") {
		return s
	}
	if platform.IsWindows {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// worktreeName is how `orbit worktree` names the copy whose worktree is at path.
func worktreeName(w git.WorktreeInfo) string {
	if w.Main {
		return "(main)"
	}
	return filepath.Base(w.Path)
}

func worktreeList(cfg *config.OrbitConfig) int {
	l, err := layoutOf(cfg)
	if err != nil {
		errorln(err.Error())
		return 1
	}
	list, err := git.ListWorktrees(l.top)
	if err != nil {
		errorln(err.Error())
		return 1
	}
	header := []string{"NAME", "BRANCH", "ORBIT", "PATH"}
	var rows [][]string
	for _, w := range list {
		if w.Bare {
			continue
		}
		root := l.rootIn(w.Path)
		branch := w.Branch
		if branch == "" {
			branch = "(detached " + w.Head[:min(7, len(w.Head))] + ")"
		}
		orbit := "stopped"
		if _, err := os.Stat(w.Path); err != nil {
			orbit = "missing"
		} else if ipc.ServedDir(&config.OrbitConfig{Root: root, Name: cfg.Name}) != "" {
			orbit = "running"
		}
		// a nested repository on another branch is worth knowing about
		for _, r := range l.settings.Repos {
			if b := currentBranch(filepath.Join(root, filepath.FromSlash(r))); b != "" && b != w.Branch {
				branch += fmt.Sprintf(" (%s: %s)", r, b)
			}
		}
		rows = append(rows, []string{worktreeName(w), branch, orbit, root})
	}
	widths := make([]int, len(header))
	for i, h := range header {
		widths[i] = len(h)
		for _, r := range rows {
			widths[i] = max(widths[i], cellWidth(r[i]))
		}
	}
	line := func(cells []string, paint func(int, string) string) {
		out := make([]string, len(cells))
		for i, c := range cells {
			out[i] = paint(i, padEnd(c, widths[i]))
		}
		fmt.Println(strings.TrimRight(strings.Join(out, "  "), " "))
	}
	line(header, func(_ int, s string) string { return bold(s) })
	for _, r := range rows {
		line(r, func(i int, s string) string {
			if i == 2 && strings.HasPrefix(s, "running") {
				return green(s)
			}
			if i == 3 {
				return dim(s)
			}
			return s
		})
	}
	return 0
}

// currentBranch is the branch checked out in the repository at path, "" when there is none (or no repository).
func currentBranch(path string) string {
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		return ""
	}
	r := proc.Exec([]string{"git", "symbolic-ref", "--quiet", "--short", "HEAD"}, proc.Options{Dir: path, Env: git.Env()})
	return strings.TrimSpace(r.Stdout)
}

// findWorktree is the linked worktree of the repository at top named name (its folder) or at the path name.
func findWorktree(top, name string) (git.WorktreeInfo, error) {
	list, err := git.ListWorktrees(top)
	if err != nil {
		return git.WorktreeInfo{}, err
	}
	abs, _ := filepath.Abs(name)
	var found []git.WorktreeInfo
	var names []string
	for _, w := range list {
		if w.Main || w.Bare {
			continue
		}
		names = append(names, filepath.Base(w.Path))
		if filepath.Base(w.Path) == name || w.Path == abs {
			found = append(found, w)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		msg := fmt.Sprintf("no worktree named %q", name)
		if s := config.Suggest(name, names); s != "" {
			msg += fmt.Sprintf(" (did you mean %q?)", s)
		} else if len(names) > 0 {
			msg += " (worktrees: " + strings.Join(names, ", ") + ")"
		}
		return git.WorktreeInfo{}, errors.New(msg)
	}
	var paths []string
	for _, w := range found {
		paths = append(paths, w.Path)
	}
	return git.WorktreeInfo{}, fmt.Errorf("%d worktrees are named %q: give the path of one (%s)", len(found), name, strings.Join(paths, ", "))
}

// removal is one worktree `orbit worktree rm` takes away.
type removal struct {
	label, repo, path string
	// force: only files worktrees.copy brought over keep git from removing it
	force bool
}

func worktreeRemove(cfg *config.OrbitConfig, name string, force bool) int {
	l, err := layoutOf(cfg)
	if err != nil {
		errorln(err.Error())
		return 1
	}
	w, err := findWorktree(l.top, name)
	if err != nil {
		errorln(err.Error())
		return 1
	}
	root := l.rootIn(w.Path)

	// the nested repositories go first (they live inside the main one's worktree)
	var steps []removal
	for _, r := range slices.Backward(l.settings.Repos) {
		p := filepath.Join(root, filepath.FromSlash(r))
		if info, err := os.Lstat(filepath.Join(p, ".git")); err != nil || info.IsDir() {
			continue // no worktree there (never made, or already removed)
		}
		steps = append(steps, removal{label: r, repo: filepath.Join(l.mainRoot, filepath.FromSlash(r)), path: p})
	}
	steps = append(steps, removal{label: filepath.Base(l.top), repo: l.top, path: w.Path})

	// check everything before touching anything
	var problems []string
	for i := range steps {
		st := &steps[i]
		dirty, err := git.Dirty(st.path)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", st.label, err))
			continue
		}
		var kept []string
		for _, line := range dirty {
			if file, untracked := strings.CutPrefix(line, "?? "); untracked {
				// git gives paths from the top of the repository; worktrees.copy and repos are from orbit.yaml
				rel, _ := filepath.Rel(root, filepath.Join(st.path, filepath.FromSlash(strings.Trim(file, `"`))))
				rel = filepath.ToSlash(rel)
				if l.copied(rel) {
					st.force = true
					continue
				}
				if st.path == w.Path && l.inRepo(rel) {
					continue // a nested repository, removed on its own
				}
			}
			kept = append(kept, line)
		}
		if len(kept) > 0 {
			more := ""
			if len(kept) > 3 {
				more = fmt.Sprintf(" (+%d more)", len(kept)-3)
			}
			problems = append(problems, fmt.Sprintf("%s has uncommitted changes: %s%s", st.label, strings.Join(kept[:min(3, len(kept))], ", "), more))
		}
		if n := git.Unpushed(st.path); n > 0 {
			problems = append(problems, fmt.Sprintf("%s has %d commit%s that %s not been pushed", st.label, n, plural(n), map[bool]string{true: "has", false: "have"}[n == 1]))
		}
	}
	if len(problems) > 0 && !force {
		for _, p := range problems {
			errorln(p)
		}
		fmt.Fprintln(os.Stderr, dim("nothing was removed; --force removes it anyway (its branches are kept)"))
		return 1
	}

	// stop the copy's stack (and clean what it left behind) before its folder goes
	stack, err := config.LoadConfig(config.LoadOptions{Dir: root, ReadOnly: true, AllowEmpty: true})
	if err != nil {
		stack = &config.OrbitConfig{Root: root, Name: cfg.Name, Services: map[string]*config.ServiceConfig{}, Groups: map[string][]string{}}
	}
	if connectIPC(stack) != nil || len(stack.Services) > 0 {
		if RunDown(stack) != 0 {
			errorln("could not stop the copy's orbit: nothing was removed")
			return 1
		}
	}

	var removed []string
	for _, st := range steps {
		if err := git.RemoveWorktree(st.repo, st.path, force || st.force); err != nil {
			errorln(fmt.Sprintf("%s: %v", st.label, err))
			if len(removed) > 0 {
				fmt.Fprintln(os.Stderr, dim("removed so far: "+strings.Join(removed, ", ")))
			}
			return 1
		}
		removed = append(removed, st.label)
		fmt.Printf("%s %s %s\n", green("✓"), bold(st.label), dim("worktree removed"))
	}
	if w.Branch != "" {
		fmt.Println(dim("branch " + w.Branch + " kept in every repository"))
	}
	return 0
}

// copied is whether rel (relative to orbit.yaml) is one of the files worktrees.copy brings over.
func (l worktreeLayout) copied(rel string) bool {
	for _, p := range l.settings.Copy {
		if ok, _ := doublestar.Match(p, rel); ok {
			return true
		}
	}
	return false
}

// inRepo is whether rel (relative to orbit.yaml) is one of worktrees.repos or inside one.
func (l worktreeLayout) inRepo(rel string) bool {
	rel = strings.TrimSuffix(rel, "/")
	for _, r := range l.settings.Repos {
		if rel == r || strings.HasPrefix(rel, r+"/") {
			return true
		}
	}
	return false
}

// worktreeSync is `orbit worktree sync`: worktrees.copy, run now, in the linked worktree of the current folder.
func worktreeSync(cfg *config.OrbitConfig) int {
	if cfg.Worktree == nil || cfg.Worktree.MainRoot == "" {
		errorln("`orbit worktree sync` copies files from the main worktree: run it in a linked worktree")
		return 1
	}
	if cfg.Worktrees == nil || len(cfg.Worktrees.Copy) == 0 {
		fmt.Println(dim("worktrees.copy lists no files"))
		return 0
	}
	copied := cfg.Worktrees.CopyWorktreeFiles(cfg.Worktree.MainRoot, cfg.Root)
	if len(copied) == 0 {
		fmt.Println(dim("nothing to copy: every file is already here (existing files are never overwritten)"))
		return 0
	}
	fmt.Printf("%s copied %s from the main worktree\n", green("✓"), strings.Join(copied, ", "))
	return 0
}
