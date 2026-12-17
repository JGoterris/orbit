package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNamedPorts(t *testing.T) {
	calls := fixedPorts(t)
	c := mustLoad(t, map[string]string{"orbit.yaml": `
services:
  api:
    cmd: java -jar api.jar
    port:
      http: auto
      management: auto
      debug: 5005
    env:
      SERVER_PORT: ${self.port.http}
      MANAGEMENT_PORT: ${self.port.management}
    health: { http: "http://localhost:${self.port.management}/actuator/health/readiness" }
  web:
    cmd: vite
    port: 3000
    env:
      API: ${services.api.url}
      MGMT: http://localhost:${services.api.port.management}
      MAIN: ${services.api.port}
`})
	if len(*calls) != 1 || fmt.Sprint((*calls)[0]) != "[api/http api/management]" {
		t.Fatalf("AutoPorts calls = %v", *calls)
	}
	api := c.Services["api"]
	if api.Port != 15000 || !api.AutoPort || len(api.NamedPorts) != 3 {
		t.Fatalf("api = %+v", api)
	}
	if np := api.NamedPorts; np[0] != (NamedPort{"http", 15000, true}) || np[1] != (NamedPort{"management", 15001, true}) || np[2] != (NamedPort{"debug", 5005, false}) {
		t.Fatalf("named ports = %+v", np)
	}
	if api.Env["SERVER_PORT"] != "15000" || api.Env["MANAGEMENT_PORT"] != "15001" || api.Health.Http != "http://localhost:15001/actuator/health/readiness" {
		t.Fatalf("api = %+v / %+v", api.Env, api.Health)
	}
	web := c.Services["web"].Env
	if web["API"] != "http://localhost:15000" || web["MGMT"] != "http://localhost:15001" || web["MAIN"] != "15000" {
		t.Fatalf("web env = %v", web)
	}
	if got := api.PortsText(); got != "http :15000 (auto) · management :15001 (auto) · debug :5005" {
		t.Fatalf("PortsText = %q", got)
	}
	if got := c.Services["web"].PortsText(); got != ":3000" {
		t.Fatalf("PortsText = %q", got)
	}

	for _, tc := range []struct{ yaml, want string }{
		{"services:\n  a: { cmd: a, port: {} }", "needs at least one named port"},
		{"services:\n  a: { cmd: a, port: { url: 1 } }", `invalid port name "url"`},
		{"services:\n  a: { cmd: a, port: { http: 0 } }", "services.a.port.http: invalid port 0"},
		{"services:\n  a: { cmd: a, port: { http: 1 } }\n  b: { cmd: 'b ${services.a.port.mgmt}' }", `service "a" has no port named "mgmt" (its ports: http)`},
		{"services:\n  a: { cmd: a, port: 1 }\n  b: { cmd: 'b ${services.a.port.mgmt}' }", `service "a" has a single port`},
		{"services:\n  a: { cmd: a, port: { http: 1 } }\n  b: { cmd: 'b ${services.a.url.http}' }", "a url has no name"},
		{"services:\n  x: { type: external, health: 'tcp:db:5432', port: { a: auto } }", "`port: auto` needs a service orbit runs itself"},
	} {
		wantContains(t, loadErr(t, map[string]string{"orbit.yaml": tc.yaml}), tc.want)
	}
}

func TestNamedPortsInAProfile(t *testing.T) {
	fixedPorts(t)
	files := map[string]string{"orbit.yaml": `
services:
  api:
    cmd: api
    port: { http: 8080, management: 9080 }
    health: http://localhost:${self.port.management}/health
profiles:
  worktree:
    services:
      api: { port: { http: auto, management: auto } }
`}
	cfg, err := loadProfiles(t, files, func(o *LoadOptions) { o.Profiles, o.ProfilesSet = []string{"worktree"}, true })
	if err != nil {
		t.Fatal(err)
	}
	if api := cfg.Services["api"]; api.Port != 15000 || api.Health.Http != "http://localhost:15001/health" || !api.NamedPorts[1].Auto {
		t.Fatalf("api = %+v", api)
	}
	cfg = mustLoad(t, files)
	if api := cfg.Services["api"]; api.Port != 8080 || api.AutoPort || api.Health.Http != "http://localhost:9080/health" {
		t.Fatalf("api = %+v", api)
	}
}

func TestReferenceDefaults(t *testing.T) {
	fixedPorts(t)
	c := mustLoad(t, map[string]string{"orbit.yaml": `
services:
  web:
    cmd: web
    env:
      A: ${services.gone.port:-0}
      B: ${services.gone.url:-http://example.com:80/x.port}
      C: ${services.nop.port:-none}
      D: ${services.api.port:-unused}
      E: ${services.api.port.http:-8080}
  nop: { cmd: nop }
  api: { cmd: api, port: 4000 }
`})
	env := c.Services["web"].Env
	want := map[string]string{"A": "0", "B": "http://example.com:80/x.port", "C": "none", "D": "4000", "E": "8080"}
	for k, v := range want {
		if env[k] != v {
			t.Fatalf("%s = %q, want %q (env %v)", k, env[k], v, env)
		}
	}
}

func TestProfilesThatRemoveServicesKeepGroupsAndReferencesWorking(t *testing.T) {
	files := map[string]string{"orbit.yaml": `
services:
  core: { cmd: core, port: 8000 }
  a: { cmd: a, port: 8001, env: { CORE: "${services.core.url}" } }
  b: { cmd: b, port: 8002 }
  web: { cmd: web, env: { B_URL: "${services.b.url}", A_PORT: "${services.a.port:-0}" } }
groups:
  backend: [core, a, b]
  only-b: [b]
  empty: []
profiles:
  solo-a:
    services: { b: null }
  typo:
    groups: { backend: [core, nope] }
`}
	cfg, err := loadProfiles(t, files, func(o *LoadOptions) { o.Profiles, o.ProfilesSet = []string{"solo-a"}, true })
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Groups["backend"], []string{"core", "a"}) {
		t.Fatalf("backend = %v", cfg.Groups["backend"])
	}
	if _, ok := cfg.Groups["only-b"]; ok || slices.Contains(cfg.GroupOrder, "only-b") {
		t.Fatalf("a group left empty by the profile goes too: %v", cfg.GroupOrder)
	}
	if _, ok := cfg.Groups["empty"]; !ok {
		t.Fatalf("a group that was always empty stays: %v", cfg.GroupOrder)
	}
	if got := cfg.Services["web"].Env["B_URL"]; got != "" {
		t.Fatalf("B_URL = %q", got)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], `services.web.env.B_URL: ${services.b.url} is empty because profile solo-a removed "b"`) {
		t.Fatalf("warnings = %q", cfg.Warnings)
	}
	// a name that never existed is still a mistake
	_, err = loadProfiles(t, files, func(o *LoadOptions) { o.Profiles, o.ProfilesSet = []string{"typo"}, true })
	if err == nil || !strings.Contains(err.Error(), `groups.backend: unknown service "nope"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestWorktreeSettingsAndCopiesWaitForNestedRepos(t *testing.T) {
	mainTop, wtTop := fakeWorktree(t, "feat-x")
	yaml := `worktrees:
  copy: [.env, "web/.env", "api/**/*.env"]
  repos: [web, ./api]
  base: [develop, main]
  setup: ["cd web && pnpm install"]
  dir: ../copies
services:
  a: { cmd: a }
`
	for _, top := range []string{mainTop, wtTop} {
		write(t, filepath.Join(top, "orbit.yaml"), yaml)
	}
	write(t, filepath.Join(mainTop, ".env"), "A=1\n")
	write(t, filepath.Join(mainTop, "web", ".env"), "W=1\n")
	write(t, filepath.Join(mainTop, "api", "conf", "x.env"), "X=1\n")
	// web already has its worktree in the copy; api does not
	write(t, filepath.Join(wtTop, "web", ".git"), "gitdir: elsewhere\n")

	c, err := LoadConfig(LoadOptions{Dir: wtTop, Env: noEnv})
	if err != nil {
		t.Fatal(err)
	}
	w := c.Worktrees
	if w == nil || !slices.Equal(w.Repos, []string{"web", "api"}) || !slices.Equal(w.Base, []string{"develop", "main"}) || w.Dir != "../copies" || len(w.Setup) != 1 {
		t.Fatalf("settings = %+v", w)
	}
	copied := slices.Clone(c.Worktree.Copied)
	slices.Sort(copied)
	if !slices.Equal(copied, []string{".env", "web/.env"}) {
		t.Fatalf("copied = %v", copied)
	}
	if _, err := os.Stat(filepath.Join(wtTop, "api")); !os.IsNotExist(err) {
		t.Fatalf("api/ must not be created before its worktree: %v", err)
	}
	write(t, filepath.Join(wtTop, "api", ".git"), "gitdir: elsewhere\n")
	if got := w.CopyWorktreeFiles(mainTop, wtTop); !slices.Equal(got, []string{"api/conf/x.env"}) {
		t.Fatalf("second copy = %v", got)
	}

	for _, tc := range []struct{ yaml, want string }{
		{"worktrees: { repos: [../other] }\nservices: { a: x }", "worktrees.repos[0]"},
		{"worktrees: { repos: [\"*\"] }\nservices: { a: x }", "no globs"},
		{"worktrees: { base: [\"-x\"] }\nservices: { a: x }", `invalid branch name "-x"`},
		{"worktrees: { setup: [\" \"] }\nservices: { a: x }", "a setup command cannot be empty"},
	} {
		wantContains(t, loadErr(t, map[string]string{"orbit.yaml": tc.yaml}), tc.want)
	}
}

func TestTaskArgs(t *testing.T) {
	c := mustLoad(t, map[string]string{"orbit.yaml": "tasks:\n  a: { cmd: x, args: positional }\n  b: { cmd: x, args: append }\n  c: x\n"})
	if !c.Tasks["a"].PositionalArgs || c.Tasks["b"].PositionalArgs || c.Tasks["c"].PositionalArgs {
		t.Fatalf("tasks = %+v %+v %+v", c.Tasks["a"], c.Tasks["b"], c.Tasks["c"])
	}
	wantContains(t, loadErr(t, map[string]string{"orbit.yaml": "tasks:\n  a: { cmd: x, args: posicional }\n"}), `tasks.a.args: invalid args "posicional"`)
	wantContains(t, loadErr(t, map[string]string{"orbit.yaml": "shell: pwsh\ntasks:\n  a: { cmd: x, args: positional }\n"}), "needs a POSIX shell")
}

func TestUnsetVariablesAreWarnedAbout(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"orbit.yaml": `
env: { A: "${SET}", B: "${UNSET_DEFAULT:-x}", C: "${UNSET_ALT:+y}", D: "$${shell}" }
tasks:
  wt:
    cmd: |-
      rama="$1"
      git checkout ${rama}
      echo ${rama} ${OTHER-}
`, ".env": "SET=1\n"})
	if len(cfg.Warnings) != 1 || !strings.HasPrefix(cfg.Warnings[0], "tasks.wt.cmd: ${rama} is not set, so it is empty (write $${rama}") {
		t.Fatalf("warnings = %q", cfg.Warnings)
	}
	if cfg.Tasks["wt"].Cmd != "rama=\"$1\"\ngit checkout \necho  " {
		t.Fatalf("cmd = %q", cfg.Tasks["wt"].Cmd)
	}
}
