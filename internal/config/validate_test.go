package config

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func yamlDoc(t *testing.T, text string) any {
	t.Helper()
	v, err := ParseYAML(text)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSchemaRefsResolve(t *testing.T) {
	root := schema()
	refs := regexp.MustCompile(`"\$ref":\s*"#/definitions/([A-Za-z]+)"`).FindAllStringSubmatch(jsonOf(root), -1)
	if len(refs) < 10 {
		t.Fatalf("only %d refs found", len(refs))
	}
	defs := root.Get("definitions").(*Map)
	for _, r := range refs {
		if !defs.Has(r[1]) {
			t.Errorf("unresolved $ref %s", r[1])
		}
	}
}

// schemaKeys is every property name the schema defines, at any depth.
func schemaKeys(node any, out map[string]bool) {
	switch x := node.(type) {
	case []any:
		for _, n := range x {
			schemaKeys(n, out)
		}
	case *Map:
		for _, k := range x.Keys() {
			if k == "properties" {
				if p, ok := x.Get(k).(*Map); ok {
					for _, pk := range p.Keys() {
						out[pk] = true
					}
				}
			}
			schemaKeys(x.Get(k), out)
		}
	}
}

func TestSchemaCoversEveryKeyTheLoaderReads(t *testing.T) {
	known := map[string]bool{}
	schemaKeys(schema(), known)
	var src strings.Builder
	for _, f := range []string{"load.go", "envfiles.go", "tasks.go", "profiles.go"} {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src.Write(data)
	}
	call := regexp.MustCompile(`\b(?:rec|doc)\.(?:Get|Has|First)\(([^)]*)\)`)
	quoted := regexp.MustCompile(`"([A-Za-z_]+)"`)
	read := map[string]bool{}
	for _, m := range call.FindAllStringSubmatch(src.String(), -1) {
		for _, q := range quoted.FindAllStringSubmatch(m[1], -1) {
			read[q[1]] = true
		}
	}
	if len(read) < 30 {
		t.Fatalf("only %d keys found in the loader", len(read))
	}
	for k := range read {
		if !known[k] {
			t.Errorf("the loader reads %q but the schema does not know it", k)
		}
	}
}

func TestDocsExampleHasNoUnknownKeys(t *testing.T) {
	data, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)```yaml\\r?\\n(name: my-stack.*?)```").FindSubmatch(data)
	if m == nil {
		t.Fatal("docs/configuration.md example not found")
	}
	if got := UnknownKeys(yamlDoc(t, string(m[1]))); len(got) != 0 {
		t.Fatalf("unknown keys in the docs/configuration.md example: %+v", got)
	}
}

func TestFixtureStackIsValid(t *testing.T) {
	res := ValidateFile(LoadOptions{Dir: filepath.Join("..", "..", "test", "fixtures", "stack"), Env: noEnv})
	if len(res.Errors) != 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
}

func TestTyposAreReportedWithSuggestion(t *testing.T) {
	doc := yamlDoc(t, `
nmae: x
services:
  api:
    cmd: run
    helth: "tcp:1"
    depend_on: [db]
    watch: { paths: [a], debonce: 1s }
    health: { http: "http://x", intervall: 1s }
    pre_start: [{ cmd: x, timout: 1s }]
    ready_when: { logg: x }
groups: { g: [api] }
`)
	want := []UnknownKey{
		{Path: "", Key: "nmae", Suggestion: "name"},
		{Path: "services.api", Key: "helth", Suggestion: "health"},
		{Path: "services.api", Key: "depend_on", Suggestion: "depends_on"},
		{Path: "services.api.watch", Key: "debonce", Suggestion: "debounce"},
		{Path: "services.api.health", Key: "intervall", Suggestion: "interval"},
		{Path: "services.api.pre_start[0]", Key: "timout", Suggestion: "timeout"},
		{Path: "services.api.ready_when", Key: "logg", Suggestion: "log"},
	}
	if got := UnknownKeys(doc); !reflect.DeepEqual(got, want) {
		t.Fatalf("unknown keys = %+v\nwant %+v", got, want)
	}
}

func TestValidFormsAreAccepted(t *testing.T) {
	doc := yamlDoc(t, `
compose: false
env: { A: 1, B: x }
services:
  a: bun run dev
  b: { command: x, environment: [K=v], dependsOn: a, env_file: [.env, { path: .x, required: false }], health: false, watch: ["src/**"] }
  c: { image: redis, ports: ["1:1", 2], volumes: [./d:/d] }
  d: { type: external, health: "tcp:db:5432" }
  e:
`)
	if got := UnknownKeys(doc); len(got) != 0 {
		t.Fatalf("unexpected unknown keys: %+v", got)
	}
}

func orbitYAML(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "orbit.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestValidateFileReturnsLoaderErrors(t *testing.T) {
	res := ValidateFile(LoadOptions{Dir: orbitYAML(t, "services:\n  a: { cmd: x, restart: sometimes }\n"), Env: noEnv})
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "restart") {
		t.Fatalf("errors = %v", res.Errors)
	}
}

func TestValidateFileReportsUnknownKeys(t *testing.T) {
	res := ValidateFile(LoadOptions{Dir: orbitYAML(t, "services:\n  a: { cmd: x, helth: 'tcp:1' }\n"), Env: noEnv})
	if res.Config == nil {
		t.Fatal("the config should still load")
	}
	want := []string{`services.a.helth: unknown key (did you mean "health"?)`}
	if !reflect.DeepEqual(res.Errors, want) {
		t.Fatalf("errors = %v, want %v", res.Errors, want)
	}
}

func TestValidFileHasNoErrors(t *testing.T) {
	res := ValidateFile(LoadOptions{Dir: orbitYAML(t, "services:\n  a: { cmd: x, port: 3000 }\ngroups: { all: [a] }\n"), Env: noEnv})
	if len(res.Errors) != 0 {
		t.Fatalf("errors = %v", res.Errors)
	}
	if !reflect.DeepEqual(res.Config.Order, []string{"a"}) {
		t.Fatalf("services = %v", res.Config.Order)
	}
}

func TestUnknownKeyInTask(t *testing.T) {
	doc := yamlDoc(t, "tasks:\n  migrate:\n    cmdd: x\n")
	got := UnknownKeys(doc)
	if len(got) != 1 || got[0].Path != "tasks.migrate" || got[0].Key != "cmdd" || got[0].Suggestion != "cmd" {
		t.Fatalf("unknown keys = %+v", got)
	}
}

func TestExtensionKeysAreNotUnknown(t *testing.T) {
	res := ValidateFile(LoadOptions{Dir: orbitYAML(t, "x-defaults: &d { cmd: sleep 1 }\nservices:\n  a: *d\n"), Env: noEnv})
	if len(res.Errors) != 0 {
		t.Fatalf("errors = %v", res.Errors)
	}
}

func TestValidateReportsEveryBrokenServiceGroupAndTask(t *testing.T) {
	yaml := "services:\n  a: { cmd: x, port: -3 }\n  b: { cmd: x, depends_on: [nope] }\n  c: { cmd: x, restart: sometimes }\n  d: { cmd: x, depends_on: [a] }\n" +
		"groups:\n  g: [b, ghost]\ntasks:\n  t: { cmd: x, depends_on: [missing] }\n"
	res := ValidateFile(LoadOptions{Dir: orbitYAML(t, yaml), Env: noEnv})
	got := strings.Join(res.Errors, "\n")
	for _, want := range []string{"services.a.port", "services.b.depends_on", "services.c.restart", "groups.g", "tasks.t.depends_on"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "services.d") || len(res.Errors) != 5 {
		t.Errorf("errors:\n%s", got)
	}
}

func TestUnknownKeysInSingleObjectOneOf(t *testing.T) {
	doc := yamlDoc(t, `
services:
  api:
    cmd: run
    env_file: { pth: .env }
    pre_start: { cmd: echo hi, timout: 5s }
`)
	got := UnknownKeys(doc)
	if len(got) != 2 {
		t.Fatalf("unknown keys = %+v, want 2", got)
	}
	if got[0].Path != "services.api.env_file" || got[0].Key != "pth" {
		t.Errorf("got[0] = %+v", got[0])
	}
	if got[1].Path != "services.api.pre_start" || got[1].Key != "timout" || got[1].Suggestion != "timeout" {
		t.Errorf("got[1] = %+v", got[1])
	}
}

func TestDotEnvQuotedCommentsEscapesAndInterpolateDollarEscape(t *testing.T) {
	env := ParseDotEnv("A=\"hello # world\" # trailing\nB='single' # note\nC=\"line1\\nline2\\\\end\"\n")
	if env["A"] != "hello # world" || env["B"] != "single" || env["C"] != "line1\nline2\\end" {
		t.Fatalf("ParseDotEnv = %#v", env)
	}
	got := Interpolate("literal=$${FOO} real=${FOO}", map[string]string{"FOO": "bar"})
	if got != "literal=${FOO} real=bar" {
		t.Fatalf("Interpolate = %q", got)
	}
}

func TestBoolPortRejectedAndComposeLongPortAndHealthNone(t *testing.T) {
	dir := orbitYAML(t, "services:\n  api: { cmd: x, port: true }\n")
	if _, err := LoadConfig(LoadOptions{Dir: dir, Env: noEnv}); err == nil {
		t.Fatal("port: true should be rejected")
	}

	cdir := t.TempDir()
	compose := "services:\n  web:\n    image: nginx\n    ports:\n      - target: 80\n    healthcheck:\n      test: [\"NONE\"]\n"
	if err := os.WriteFile(filepath.Join(cdir, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(LoadOptions{Dir: cdir, Env: noEnv})
	if err != nil {
		t.Fatalf("Load compose: %v", err)
	}
	web := cfg.Services["web"]
	if web == nil {
		t.Fatal("missing web service")
	}
	if web.Port != 0 || !reflect.DeepEqual(web.Ports, []string{"80"}) {
		t.Fatalf("long port without published fabricated host port: port=%d ports=%v", web.Port, web.Ports)
	}
	if web.Health != nil {
		t.Fatalf("healthcheck NONE should disable healthcheck, got %+v", web.Health)
	}
}

func TestReadEnvFilesReturnsErrorOnUnreadableRequiredFile(t *testing.T) {
	dir := t.TempDir()
	// a directory cannot be read as a regular file, triggering a non-ErrNotExist error portably
	bad := filepath.Join(dir, "adir")
	if err := os.Mkdir(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := ReadEnvFiles([]EnvFileRef{{Path: bad, Required: true}})
	if err == nil {
		t.Fatal("expected error reading unreadable required env_file")
	}
}

func TestRemovedComposeServiceExcludedFromPortRefs(t *testing.T) {
	dir := t.TempDir()
	compose := "services:\n  db:\n    image: postgres\n    ports:\n      - \"5432:5432\"\n  api:\n    image: alpine\n"
	orbit := "services:\n  web:\n    cmd: sleep 1\n    port: auto\n"
	local := "services:\n  db: null\n"
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "orbit.yaml"), []byte(orbit), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "orbit.local.yaml"), []byte(local), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(LoadOptions{Dir: dir, Env: noEnv})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, exists := cfg.Services["db"]; exists {
		t.Fatal("removed compose service db should not exist")
	}
	if cfg.Services["web"].Port == 0 {
		t.Fatalf("web auto port was not assigned: %+v", cfg.Services["web"])
	}
}

func TestHealthMutualExclusionAndProfileExtensionKeys(t *testing.T) {
	badDir := orbitYAML(t, "services:\n  api:\n    cmd: sleep 1\n    health: { http: 'http://localhost:8080', tcp: 8080 }\n")
	if _, err := LoadConfig(LoadOptions{Dir: badDir, Env: noEnv}); err == nil || !strings.Contains(err.Error(), "only specify one") {
		t.Fatalf("expected mutual exclusion error, got %v", err)
	}

	// UnknownKeys still checks properties inside health even though health has a oneOf constraint
	doc := yamlDoc(t, "services:\n  api:\n    cmd: sleep 1\n    health: { http: 'http://localhost:8080', intervall: 1s }\n")
	got := UnknownKeys(doc)
	if len(got) != 1 || got[0].Key != "intervall" || got[0].Suggestion != "interval" {
		t.Fatalf("UnknownKeys(health) = %+v", got)
	}

	// x-* extension keys inside a profile are allowed
	profDir := orbitYAML(t, "services:\n  api: { cmd: sleep 1 }\nprofiles:\n  dev:\n    x-note: ok\n    services:\n      api: { cmd: sleep 2 }\n")
	cfg, err := LoadConfig(LoadOptions{Dir: profDir, Env: noEnv, Profiles: []string{"dev"}, ProfilesSet: true})
	if err != nil {
		t.Fatalf("profile with x-* failed: %v", err)
	}
	if cfg.Services["api"].Cmd != "sleep 2" {
		t.Fatalf("cmd = %q", cfg.Services["api"].Cmd)
	}
}

func TestLoadOptionsInjectAutoPortsAndPluginTypes(t *testing.T) {
	dir := orbitYAML(t, "services:\n  k:\n    type: custom\n    port: auto\n    with: { ns: dev }\n")
	cfg, err := LoadConfig(LoadOptions{
		Dir: dir,
		Env: noEnv,
		AutoPorts: func(_, _ string, wanted []string, _ map[int]bool) (map[string]int, error) {
			out := map[string]int{}
			for i, w := range wanted {
				out[w] = 19000 + i
			}
			return out, nil
		},
		PluginTypes: func() map[string]string {
			return map[string]string{"custom": "demo"}
		},
	})
	if err != nil {
		t.Fatalf("LoadConfig with injected hooks failed: %v", err)
	}
	if cfg.Services["k"].Port != 19000 || cfg.Services["k"].Type != "custom" {
		t.Fatalf("service k = %+v", cfg.Services["k"])
	}
}
