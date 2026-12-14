package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	slashpath "path"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/bmatcuk/doublestar/v4"
)

var copyTmpSeq atomic.Uint64

// Worktree is the linked git worktree (`git worktree add`) a project lives in. Two worktrees of a repo are two copies
// of the same project: orbit keeps their containers, compose projects and named volumes apart by Instance, while the
// main worktree keeps the names it always had.
type Worktree struct {
	// Name is git's name for the worktree (the folder under .git/worktrees)
	Name string `json:"name"`
	// Instance is Name made safe for docker names
	Instance string `json:"instance"`
	// MainRoot is the folder of the same orbit.yaml in the main worktree; "" when there is none (a bare repository)
	MainRoot string `json:"mainRoot,omitempty"`
	// Copied are the files `worktrees.copy` brought over from MainRoot in this load, relative to the project root
	Copied []string `json:"copied,omitempty"`
}

var instanceUnsafe = regexp.MustCompile(`[^a-z0-9_-]+`)

// DetectWorktree is the linked worktree that holds root, nil when root is in a main worktree or in no repository.
// It reads the `.git` file git leaves in a linked worktree (`gitdir: <repo>/.git/worktrees/<name>`), without
// running git.
func DetectWorktree(root string) *Worktree {
	for dir := root; ; {
		info, err := os.Stat(filepath.Join(dir, ".git"))
		switch {
		case err == nil && info.IsDir():
			return nil
		case err == nil:
			return linkedWorktree(dir, root)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

// linkedWorktree reads the `.git` file of top, the top folder of a worktree. Submodules have one too, pointing
// under .git/modules: they are not worktrees.
func linkedWorktree(top, root string) *Worktree {
	data, err := os.ReadFile(filepath.Join(top, ".git"))
	if err != nil {
		return nil
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return nil
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(top, gitdir)
	}
	gitdir = filepath.Clean(gitdir)
	if filepath.Base(filepath.Dir(gitdir)) != "worktrees" {
		return nil
	}
	wt := &Worktree{Name: filepath.Base(gitdir)}
	wt.Instance = strings.Trim(instanceUnsafe.ReplaceAllString(strings.ToLower(wt.Name), "-"), "-")
	if wt.Instance == "" {
		wt.Instance = "worktree"
	}
	common := filepath.Dir(filepath.Dir(gitdir))
	if data, err := os.ReadFile(filepath.Join(gitdir, "commondir")); err == nil {
		if c := strings.TrimSpace(string(data)); c != "" {
			if !filepath.IsAbs(c) {
				c = filepath.Join(gitdir, c)
			}
			common = filepath.Clean(c)
		}
	}
	// the main worktree is the folder of the repository's .git; a bare repository has none
	if filepath.Base(common) == ".git" {
		if rel, err := filepath.Rel(top, root); err == nil {
			wt.MainRoot = filepath.Join(filepath.Dir(common), rel)
		}
	}
	return wt
}

// CopiedNotice tells what `worktrees.copy` brought over in this load; "" when nothing.
func (c *OrbitConfig) CopiedNotice() string {
	if c == nil || c.Worktree == nil || len(c.Worktree.Copied) == 0 {
		return ""
	}
	return "copied " + strings.Join(c.Worktree.Copied, ", ") + " from the main worktree (worktrees.copy)"
}

// Scope is the name orbit gives the things of this copy of the project that live outside its folder (containers,
// compose projects, named volumes): the project's name, with the worktree's in a linked worktree.
func (c *OrbitConfig) Scope() string {
	if c.Worktree == nil {
		return c.Name
	}
	return withInstance(c.Name, c.Worktree.Instance)
}

// withInstance is name for the copy of the project in the worktree instance. A name that already carries it is left
// alone: a project named after its folder is named after the worktree's folder, which git names the worktree after.
func withInstance(name, instance string) string {
	n := strings.ToLower(name)
	if n == instance || strings.HasSuffix(n, "-"+instance) {
		return name
	}
	return name + "-" + instance
}

// worktreeCopyPatterns reads `worktrees: { copy: [...] }`: paths or globs relative to orbit.yaml, which must stay
// inside the project.
func worktreeCopyPatterns(doc *Map) []string {
	raw, ok := doc.Lookup("worktrees")
	if !ok || raw == nil {
		return nil
	}
	rec := asRecord(raw, "worktrees")
	patterns := asStringList(rec.Get("copy"), "worktrees.copy")
	for i, p := range patterns {
		path := fmt.Sprintf("worktrees.copy[%d]", i)
		clean := filepath.ToSlash(filepath.Clean(strings.TrimPrefix(p, "./")))
		// rooted (/x, \x) and drive (C:x) paths are absolute enough on Windows, whatever filepath.IsAbs says there
		rooted := strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || len(p) >= 2 && p[1] == ':'
		// orbit.yaml is shared across systems: a backslash climbs out on Windows, so it does everywhere
		slashed := slashpath.Clean(strings.ReplaceAll(p, `\`, "/"))
		up := func(c string) bool { return c == ".." || strings.HasPrefix(c, "../") }
		if strings.TrimSpace(p) == "" || filepath.IsAbs(p) || rooted || up(clean) || up(slashed) {
			fail(fmt.Sprintf("%s must be a path inside the project", jsonOf(p)), path)
		}
		if !doublestar.ValidatePattern(clean) {
			fail(fmt.Sprintf("invalid glob %s", jsonOf(p)), path)
		}
		patterns[i] = clean
	}
	return patterns
}

// copyFromMain copies the files matching patterns that root lacks from the main worktree. Files that exist are never
// touched, so a worktree keeps the changes made to its copies. It returns what it copied, relative to root.
func copyFromMain(patterns []string, mainRoot, root string) []string {
	srcRoot, err := os.OpenRoot(mainRoot)
	if err != nil {
		return nil
	}
	defer srcRoot.Close()
	dstRoot, err := os.OpenRoot(root)
	if err != nil {
		return nil
	}
	defer dstRoot.Close()

	var copied []string
	mainFS := srcRoot.FS()
	for _, pattern := range patterns {
		matches, err := doublestar.Glob(mainFS, pattern, doublestar.WithFilesOnly(), doublestar.WithNoFollow())
		if err != nil {
			continue
		}
		for _, rel := range matches {
			if hasSymlinkComponent(srcRoot, rel) {
				continue
			}
			if _, err := dstRoot.Lstat(rel); err == nil || !os.IsNotExist(err) {
				continue
			}
			if copyFileRoot(srcRoot, dstRoot, rel) == nil {
				copied = append(copied, rel)
			}
		}
	}
	return copied
}

// hasSymlinkComponent reports whether rel or any of its parent directories inside r is a symlink.
func hasSymlinkComponent(r *os.Root, rel string) bool {
	clean := slashpath.Clean(rel)
	if clean == "." || clean == "" || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "..") {
		return true
	}
	parts := strings.Split(clean, "/")
	cur := ""
	for _, part := range parts {
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		info, err := r.Lstat(cur)
		if err != nil {
			return true
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

func copyFileRoot(srcRoot, dstRoot *os.Root, rel string) error {
	info, err := srcRoot.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return fs.ErrInvalid
	}
	in, err := srcRoot.Open(rel)
	if err != nil {
		return err
	}
	defer in.Close()
	dir := slashpath.Dir(rel)
	if dir != "." {
		if err := dstRoot.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if hasSymlinkComponent(dstRoot, dir) {
			return fs.ErrInvalid
		}
	}
	// write to a unique temp file inside dstRoot and hard-link it into place so concurrent loaders never see a
	// half-written file and an existing destination is never overwritten.
	tmpName := fmt.Sprintf(".orbit-copy-%d-%d.tmp", os.Getpid(), copyTmpSeq.Add(1))
	tmpRel := tmpName
	if dir != "." {
		tmpRel = dir + "/" + tmpName
	}
	out, err := dstRoot.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		dstRoot.Remove(tmpRel)
		return err
	}
	if err := out.Close(); err != nil {
		dstRoot.Remove(tmpRel)
		return err
	}
	defer dstRoot.Remove(tmpRel)
	if err := dstRoot.Link(tmpRel, rel); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return err
		}
		// filesystems without hard links (e.g. FAT/exFAT): only rename when rel does not exist
		if _, statErr := dstRoot.Lstat(rel); statErr == nil || !os.IsNotExist(statErr) {
			return fs.ErrExist
		}
		return dstRoot.Rename(tmpRel, rel)
	}
	return nil
}

// namedVolume is whether the source of a `-v` mapping is a docker named volume rather than a host path.
func namedVolume(source string) bool {
	if source == "" || strings.ContainsAny(source, `/\~`) || strings.HasPrefix(source, ".") {
		return false
	}
	// C:foo is a drive-relative path on Windows
	return !(len(source) >= 2 && source[1] == ':')
}

// isolateVolumes gives the named volumes of a docker service the worktree's suffix: `pgdata:/data` becomes
// `pgdata-<instance>:/data`, so the copy of the project in a worktree does not share the main one's data.
func isolateVolumes(volumes []string, instance string) []string {
	out := make([]string, len(volumes))
	for i, v := range volumes {
		// a Windows host path (C:\data:/data) holds a colon of its own: it is no named volume either way
		if len(v) >= 3 && v[1] == ':' && (v[2] == '\\' || v[2] == '/') {
			out[i] = v
			continue
		}
		source, rest, found := strings.Cut(v, ":")
		if found && namedVolume(source) {
			v = source + "-" + instance + ":" + rest
		}
		out[i] = v
	}
	return out
}
