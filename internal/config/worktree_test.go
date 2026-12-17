package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeWorktree lays out what `git worktree add` leaves on disk: <main>/.git/worktrees/<name> and a .git file in the
// worktree that points to it.
func fakeWorktree(t *testing.T, name string) (mainTop, wtTop string) {
	t.Helper()
	base := t.TempDir()
	mainTop, wtTop = filepath.Join(base, "shop"), filepath.Join(base, name)
	admin := filepath.Join(mainTop, ".git", "worktrees", name)
	write(t, filepath.Join(admin, "commondir"), "../..\n")
	write(t, filepath.Join(admin, "gitdir"), filepath.Join(wtTop, ".git")+"\n")
	write(t, filepath.Join(wtTop, ".git"), "gitdir: "+admin+"\n")
	return mainTop, wtTop
}

func TestDetectWorktree(t *testing.T) {
	mainTop, wtTop := fakeWorktree(t, "Feat.X")
	os.MkdirAll(filepath.Join(wtTop, "app"), 0o755)
	wt := DetectWorktree(filepath.Join(wtTop, "app"))
	if wt == nil || wt.Name != "Feat.X" || wt.Instance != "feat-x" || wt.MainRoot != filepath.Join(mainTop, "app") {
		t.Fatalf("worktree = %+v", wt)
	}
	if wt := DetectWorktree(mainTop); wt != nil {
		t.Fatalf("main worktree = %+v", wt)
	}
	if wt := DetectWorktree(t.TempDir()); wt != nil {
		t.Fatalf("no repository = %+v", wt)
	}

	// a submodule has a .git file too, pointing under .git/modules
	sub := filepath.Join(mainTop, "lib")
	write(t, filepath.Join(sub, ".git"), "gitdir: ../.git/modules/lib\n")
	if wt := DetectWorktree(sub); wt != nil {
		t.Fatalf("submodule = %+v", wt)
	}

	// a relative gitdir, and a bare repository (no main worktree)
	base := t.TempDir()
	write(t, filepath.Join(base, "repo.git", "worktrees", "b", "commondir"), "../..")
	write(t, filepath.Join(base, "b", ".git"), "gitdir: ../repo.git/worktrees/b")
	if wt := DetectWorktree(filepath.Join(base, "b")); wt == nil || wt.Name != "b" || wt.MainRoot != "" {
		t.Fatalf("bare = %+v", wt)
	}
}

func TestDetectWorktreeOfARealGitWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	base := t.TempDir()
	mainTop := filepath.Join(base, "main")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	os.MkdirAll(mainTop, 0o755)
	git(mainTop, "init", "-q")
	write(t, filepath.Join(mainTop, "README"), "x")
	git(mainTop, "add", ".")
	git(mainTop, "commit", "-qm", "init")
	git(mainTop, "worktree", "add", "-q", filepath.Join(base, "feature"), "-b", "feature")

	wt := DetectWorktree(filepath.Join(base, "feature"))
	if wt == nil || wt.Name != "feature" {
		t.Fatalf("worktree = %+v", wt)
	}
	// the temp dir may be reached through a symlink (macOS /var → /private/var): compare what they point to
	got, _ := filepath.EvalSymlinks(wt.MainRoot)
	want, _ := filepath.EvalSymlinks(mainTop)
	if got != want {
		t.Fatalf("main root = %s, want %s", wt.MainRoot, mainTop)
	}
}

func TestWithInstance(t *testing.T) {
	for _, tc := range []struct{ name, inst, want string }{
		{"shop", "feat-x", "shop-feat-x"},
		{"feat-x", "feat-x", "feat-x"},           // named after the worktree's folder
		{"shop-feat-x", "feat-x", "shop-feat-x"}, // the folder was shop-feat-x
		{"Shop-Feat-X", "feat-x", "Shop-Feat-X"},
	} {
		if got := withInstance(tc.name, tc.inst); got != tc.want {
			t.Errorf("withInstance(%q, %q) = %q, want %q", tc.name, tc.inst, got, tc.want)
		}
	}
}

func TestLoadInAWorktree(t *testing.T) {
	mainTop, wtTop := fakeWorktree(t, "feat-x")
	yaml := `name: shop
worktrees:
  copy: [.env, orbit.local.yaml, "**/secret.txt", missing.env]
compose_project: shopc
services:
  db:
    image: postgres:16
    volumes: ["pgdata:/var/lib/postgresql/data", "./init:/docker-entrypoint-initdb.d", "/abs:/abs"]
  api:
    cmd: api --token ${TOKEN}
    env_file: .env
`
	compose := "services:\n  cache: { image: redis }\n"
	for _, top := range []string{mainTop, wtTop} {
		write(t, filepath.Join(top, "orbit.yaml"), yaml)
		write(t, filepath.Join(top, "compose.yaml"), compose)
	}
	write(t, filepath.Join(mainTop, ".env"), "TOKEN=from-main\n")
	write(t, filepath.Join(mainTop, "orbit.local.yaml"), "services:\n  api: { description: local }\n")
	write(t, filepath.Join(mainTop, "deep", "dir", "secret.txt"), "s")
	write(t, filepath.Join(wtTop, "deep", "keep", "secret.txt"), "mine")
	write(t, filepath.Join(mainTop, "deep", "keep", "secret.txt"), "theirs")

	c, err := LoadConfig(LoadOptions{Dir: wtTop, Env: noEnv})
	if err != nil {
		t.Fatal(err)
	}
	if c.Worktree == nil || c.Scope() != "shop-feat-x" {
		t.Fatalf("worktree = %+v, scope %q", c.Worktree, c.Scope())
	}
	copied := slices.Clone(c.Worktree.Copied)
	slices.Sort(copied)
	if strings.Join(copied, ",") != ".env,deep/dir/secret.txt,orbit.local.yaml" {
		t.Fatalf("copied = %v", copied)
	}
	if !strings.Contains(c.CopiedNotice(), "from the main worktree") {
		t.Fatalf("notice = %q", c.CopiedNotice())
	}
	if data, _ := os.ReadFile(filepath.Join(wtTop, "deep", "keep", "secret.txt")); string(data) != "mine" {
		t.Fatalf("an existing file was overwritten: %q", data)
	}
	// the copies are read in the same load
	if c.Services["api"].Cmd != "api --token from-main" || c.Services["api"].Description != "local" {
		t.Fatalf("api = %+v", c.Services["api"])
	}
	if got := c.Services["cache"].ComposeProject; got != "shopc-feat-x" {
		t.Fatalf("compose project = %q", got)
	}
	vols := c.Services["db"].Volumes
	if vols[0] != "pgdata-feat-x:/var/lib/postgresql/data" || vols[1] != filepath.Join(wtTop, "init")+":/docker-entrypoint-initdb.d" || vols[2] != "/abs:/abs" {
		t.Fatalf("volumes = %v", vols)
	}

	// a second load copies nothing, and the main worktree keeps its names
	if again, err := LoadConfig(LoadOptions{Dir: wtTop, Env: noEnv}); err != nil || len(again.Worktree.Copied) != 0 {
		t.Fatalf("again = %+v, %v", again.Worktree, err)
	}
	m, err := LoadConfig(LoadOptions{Dir: mainTop, Env: noEnv})
	if err != nil {
		t.Fatal(err)
	}
	if m.Worktree != nil || m.Scope() != "shop" || m.Services["cache"].ComposeProject != "shopc" || m.Services["db"].Volumes[0] != "pgdata:/var/lib/postgresql/data" {
		t.Fatalf("main = %+v, %v", m.Worktree, m.Services["db"].Volumes)
	}
}

func TestWorktreesCopyMustStayInTheProject(t *testing.T) {
	for _, p := range []string{"../secrets", "/etc/passwd", "a/../../b", `\server\share`, `C:\Windows`, "C:x", `..\up`, `a\..\..\b`} {
		got := loadErr(t, map[string]string{"orbit.yaml": "worktrees: { copy: ['" + p + "'] }\nservices:\n  a: { cmd: a }"})
		wantContains(t, got, "worktrees.copy[0]")
		wantContains(t, got, "must be a path inside the project")
	}
}

func TestIsolateVolumes(t *testing.T) {
	got := isolateVolumes([]string{"pgdata:/data", "pgdata:/data:ro", `C:\work\init:/init`, "D:/work/x:/x", "/abs:/abs", "./rel:/rel", "anon"}, "wt")
	want := []string{"pgdata-wt:/data", "pgdata-wt:/data:ro", `C:\work\init:/init`, "D:/work/x:/x", "/abs:/abs", "./rel:/rel", "anon"}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
}

func TestNamedVolume(t *testing.T) {
	for v, want := range map[string]bool{"pgdata": true, "my_vol-1": true, "./data": false, "/data": false, "~/data": false, "C:data": false, `C:\data`: false, "": false, "..": false} {
		if got := namedVolume(v); got != want {
			t.Errorf("namedVolume(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestWorktreeCopyRejectsSymlinksAndReadOnlySkipsCopy(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.txt")
	os.WriteFile(outside, []byte("TOP_SECRET\n"), 0o600)

	mainRoot := t.TempDir()
	wtRoot := t.TempDir()
	os.WriteFile(filepath.Join(mainRoot, ".env"), []byte("OK=1\n"), 0o600)
	if err := os.Symlink(outside, filepath.Join(mainRoot, "link.env")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	os.MkdirAll(filepath.Join(mainRoot, "sub"), 0o755)
	os.WriteFile(filepath.Join(mainRoot, "sub", "a.env"), []byte("SUB=1\n"), 0o600)
	os.Symlink(filepath.Dir(outside), filepath.Join(wtRoot, "sub"))

	copied := copyFromMain([]string{".env", "link.env", "sub/a.env"}, nil, mainRoot, wtRoot)
	if !slices.Equal(copied, []string{".env"}) {
		t.Fatalf("copied = %v, want only [.env]", copied)
	}
	if _, err := os.Lstat(filepath.Join(wtRoot, "link.env")); !os.IsNotExist(err) {
		t.Fatal("symlink source was copied into worktree")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(outside), "a.env")); !os.IsNotExist(err) {
		t.Fatal("symlink destination allowed write outside worktree")
	}
}

func TestLocalYAMLProfilesAndRejectsWorktreesAndBadNames(t *testing.T) {
	// orbit.local.yaml can set default_profiles and define profiles
	dir := project(t, map[string]string{
		"orbit.yaml":       "services:\n  api: { cmd: echo api }\nprofiles:\n  debug:\n    services:\n      dbg: { cmd: echo dbg }\n",
		"orbit.local.yaml": "default_profiles: [debug]\nprofiles:\n  extra:\n    services:\n      ex: { cmd: echo ex }\n",
	})
	cfg, err := LoadConfig(LoadOptions{Dir: dir, Env: noEnv})
	if err != nil {
		t.Fatalf("local profiles failed: %v", err)
	}
	if !slices.Equal(cfg.Profiles, []string{"debug"}) || cfg.Services["dbg"] == nil {
		t.Fatalf("expected default_profiles from orbit.local.yaml: profiles=%v services=%v", cfg.Profiles, cfg.Order)
	}

	// orbit.local.yaml must reject worktrees
	badWT := loadErr(t, map[string]string{
		"orbit.yaml":       "services:\n  api: { cmd: echo api }\n",
		"orbit.local.yaml": "worktrees:\n  copy: [.env]\n",
	})
	wantContains(t, badWT, "worktrees")

	// dot and path-separator names must be rejected
	for _, bad := range []string{".", "..", "a/b", `a\b`} {
		got := loadErr(t, map[string]string{
			"orbit.yaml": "services:\n  '" + bad + "': { cmd: echo x }\n",
		})
		wantContains(t, got, "invalid service name")
	}

	// IsSecretEnv catches embedded URL credentials and auth keys
	if !IsSecretEnv("DATABASE_URL", "postgres://user:pass@localhost:5432/app") {
		t.Error("expected DATABASE_URL with password to be secret")
	}
	if IsSecretEnv("DATABASE_URL", "postgres://localhost:5432/app") {
		t.Error("expected passwordless DATABASE_URL not to be secret")
	}
	if !IsSecretEnv("AUTH_HEADER", "Bearer xyz") || !IsSecretEnv("JWT", "abc") {
		t.Error("expected AUTH_HEADER and JWT to be secret")
	}
}

func TestWorktreeProfilesStartActiveInLinkedWorktrees(t *testing.T) {
	mainTop, wtTop := fakeWorktree(t, "feat-x")
	yaml := `name: shop
default_profiles: [light]
worktrees:
  profiles: [worktree]
services:
  api: { cmd: api, port: 8080 }
profiles:
  light: { services: { api: { description: light } } }
  worktree: { services: { api: { port: auto } } }
  other: {}
`
	for _, top := range []string{mainTop, wtTop} {
		write(t, filepath.Join(top, "orbit.yaml"), yaml)
	}
	load := func(dir string, edit func(*LoadOptions)) *OrbitConfig {
		t.Helper()
		opts := LoadOptions{Dir: dir, Env: noEnv, AutoPorts: func(_, _ string, wanted []string, _ map[int]bool) (map[string]int, error) {
			out := map[string]int{}
			for i, n := range wanted {
				out[n] = 12000 + i
			}
			return out, nil
		}}
		if edit != nil {
			edit(&opts)
		}
		c, err := LoadConfig(opts)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := load(wtTop, nil); !slices.Equal(c.Profiles, []string{"light", "worktree"}) || !c.Services["api"].AutoPort {
		t.Fatalf("linked worktree: profiles = %v, api = %+v", c.Profiles, c.Services["api"])
	}
	if c := load(mainTop, nil); !slices.Equal(c.Profiles, []string{"light"}) || c.Services["api"].Port != 8080 {
		t.Fatalf("main worktree: profiles = %v", c.Profiles)
	}
	// what the user chose still wins
	if c := load(wtTop, func(o *LoadOptions) { o.Profiles, o.ProfilesSet = []string{"other"}, true }); !slices.Equal(c.Profiles, []string{"other"}) {
		t.Fatalf("--profile: %v", c.Profiles)
	}
	if c := load(wtTop, func(o *LoadOptions) {
		o.SavedProfiles = func(string, string) ([]string, bool) { return []string{"worktree", "other"}, true }
	}); !slices.Equal(c.Profiles, []string{"worktree", "other"}) {
		t.Fatalf("saved: %v", c.Profiles)
	}

	// an unknown name is an error wherever the project is
	write(t, filepath.Join(mainTop, "orbit.yaml"), strings.Replace(yaml, "profiles: [worktree]", "profiles: [wortkree]", 1))
	_, err := LoadConfig(LoadOptions{Dir: mainTop, Env: noEnv})
	if err == nil || !strings.Contains(err.Error(), "worktrees.profiles[0]") || !strings.Contains(err.Error(), `did you mean "worktree"`) {
		t.Fatalf("err = %v", err)
	}
}
