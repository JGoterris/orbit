package config

import (
	"fmt"
	"net"
	"strconv"
	"testing"
)

// fixedPorts makes AutoPorts hand out 15000, 15001… in the order asked, recording the calls.
func fixedPorts(t *testing.T) *[][]string {
	t.Helper()
	var calls [][]string
	old := AutoPorts
	AutoPorts = func(root, project string, wanted []string, reserved map[int]bool) (map[string]int, error) {
		calls = append(calls, wanted)
		out := map[string]int{}
		next := 15000
		for _, n := range wanted {
			for reserved[next] {
				next++
			}
			out[n] = next
			next++
		}
		return out, nil
	}
	t.Cleanup(func() { AutoPorts = old })
	return &calls
}

func TestPortAutoAndReferences(t *testing.T) {
	calls := fixedPorts(t)
	c := mustLoad(t, map[string]string{"orbit.yaml": `
name: demo
env:
  API_URL: ${services.api.url}
services:
  db:
    image: postgres:16
    port: auto
    ports: ["${services.db.port}:5432"]
  api:
    cmd: node server.js --port ${services.api.port}
    port: auto
    env:
      DATABASE_URL: postgres://localhost:${services.db.port}/app
    health: http://localhost:${services.api.port}/health
    depends_on: [db]
  web:
    cmd: vite
    port: 5173
    url: http://localhost:${services.web.port}/app
tasks:
  migrate:
    cmd: migrate -url postgres://localhost:${services.db.port}/app
    env: { WEB: "${services.web.url}" }
`})
	if len(*calls) != 1 || fmt.Sprint((*calls)[0]) != "[db api]" {
		t.Fatalf("AutoPorts calls = %v", *calls)
	}
	db, api := c.Services["db"], c.Services["api"]
	if db.Port != 15000 || !db.AutoPort || api.Port != 15001 || !api.AutoPort || c.Services["web"].AutoPort {
		t.Fatalf("db = %d %v, api = %d %v", db.Port, db.AutoPort, api.Port, api.AutoPort)
	}
	for _, tc := range []struct{ got, want string }{
		{db.Ports[0], "15000:5432"},
		{api.Cmd, "node server.js --port 15001"},
		{api.Env["DATABASE_URL"], "postgres://localhost:15000/app"},
		{api.Env["API_URL"], "http://localhost:15001"},
		{api.Health.Http, "http://localhost:15001/health"},
		{c.Services["web"].URL, "http://localhost:5173/app"},
		{c.Tasks["migrate"].Cmd, "migrate -url postgres://localhost:15000/app"},
		{c.Tasks["migrate"].Env["WEB"], "http://localhost:5173/app"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
	}
}

func TestPortAutoAvoidsTheProjectsOwnPorts(t *testing.T) {
	fixedPorts(t)
	c := mustLoad(t, map[string]string{"orbit.yaml": `
services:
  a: { cmd: a, port: 15000 }
  b: { cmd: b, port: auto }
  c: { image: redis, ports: ["15001:6379"] }
`})
	if p := c.Services["b"].Port; p != 15002 {
		t.Fatalf("b = %d, want 15002", p)
	}
}

func TestReferenceToComposeService(t *testing.T) {
	c := mustLoad(t, map[string]string{
		"compose.yaml": "services:\n  redis: { image: redis, ports: ['6380:6379'] }",
		"orbit.yaml":   "services:\n  api: { cmd: 'api --redis localhost:${services.redis.port}' }",
	})
	if got := c.Services["api"].Cmd; got != "api --redis localhost:6380" {
		t.Fatalf("cmd = %q", got)
	}
}

func TestReferenceComesFromProfile(t *testing.T) {
	fixedPorts(t)
	dir := project(t, map[string]string{"orbit.yaml": `
services:
  api: { cmd: api, env: { TRACING: "${services.jaeger.port}" } }
profiles:
  debug:
    services:
      jaeger: { image: jaegertracing/all-in-one, port: auto }
`})
	c, err := LoadConfig(LoadOptions{Dir: dir, Env: noEnv, Profiles: []string{"debug"}, ProfilesSet: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Services["api"].Env["TRACING"]; got != "15000" {
		t.Fatalf("TRACING = %q", got)
	}
	_, err = LoadConfig(LoadOptions{Dir: dir, Env: noEnv, ProfilesSet: true})
	if err == nil {
		t.Fatal("expected an error without the profile")
	}
	wantContains(t, err.Error(), `services.api.env.TRACING: reference to unknown service "jaeger"`)
}

func TestReferenceErrors(t *testing.T) {
	fixedPorts(t)
	for _, tc := range []struct{ yaml, want string }{
		{"services:\n  api: { cmd: 'x ${services.apu.port}' }", `services.api.cmd: reference to unknown service "apu" — did you mean "api"?`},
		{"services:\n  api: { cmd: 'x ${services.w.port}' }\n  w: { cmd: w }", `service "w" has no port to refer to`},
		{"services:\n  api: { cmd: 'x ${services.api.prot}', port: 1 }", `a service reference ends in .port, .port.<name> or .url — did you mean .port?`},
		{"services:\n  api: { cmd: 'x ${services.api}', port: 1 }", `a service reference ends in .port, .port.<name> or .url`},
		{"services:\n  x: { type: external, health: 'tcp:db:5432', port: auto }", "`port: auto` needs a service orbit runs itself"},
		{"services:\n  a: { cmd: a, port: 1, url: '${services.b.url}' }\n  b: { cmd: b, port: 2 }\n  c: { cmd: 'c ${services.a.url}' }", `the url of "a" can only refer to ports`},
	} {
		wantContains(t, loadErr(t, map[string]string{"orbit.yaml": tc.yaml}), tc.want)
	}
}

func TestValidateReportsEveryBadReference(t *testing.T) {
	fixedPorts(t)
	dir := project(t, map[string]string{"orbit.yaml": `
services:
  api: { cmd: 'x ${services.nope.port}', env: { A: "${services.other.port}" } }
`})
	errs := ValidateFile(LoadOptions{Dir: dir, Env: noEnv}).Errors
	if len(errs) != 2 {
		t.Fatalf("errors = %v", errs)
	}
}

func TestPickPortSkipsBusyAndAvoided(t *testing.T) {
	seed := "seed"
	first := PickPort(seed, nil)
	if first < AutoPortMin || first > AutoPortMax {
		t.Fatalf("port %d out of range", first)
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(first))
	if err != nil {
		t.Skip("cannot listen:", err)
	}
	defer l.Close()
	second := PickPort(seed, nil)
	if second == first {
		t.Fatalf("picked the busy port %d", first)
	}
	if third := PickPort(seed, map[int]bool{second: true}); third == second || third == first {
		t.Fatalf("third = %d (first %d, second %d)", third, first, second)
	}
}

func TestSelfReferences(t *testing.T) {
	fixedPorts(t)
	c := mustLoad(t, map[string]string{"orbit.yaml": `
services:
  db:
    image: postgres:16
    port: auto
    ports: ["${self.port}:5432"]
  web:
    cmd: vite --port ${self.port}
    port: auto
    url: http://localhost:${self.port}/app
    env: { PORT: "${self.port}", SELF: "${self.url}", DB: "${services.db.port}" }
    health: http://localhost:${self.port}/health
`})
	web := c.Services["web"]
	for _, tc := range []struct{ got, want string }{
		{c.Services["db"].Ports[0], "15000:5432"},
		{web.Cmd, "vite --port 15001"},
		{web.URL, "http://localhost:15001/app"},
		{web.Env["PORT"], "15001"},
		{web.Env["SELF"], "http://localhost:15001/app"},
		{web.Env["DB"], "15000"},
		{web.Health.Http, "http://localhost:15001/health"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
	}
}

func TestSelfOutsideAServiceIsAnError(t *testing.T) {
	for _, tc := range []struct{ yaml, want string }{
		{"env: { A: '${self.port}' }\nservices:\n  api: { cmd: api, port: 1 }", "env.A: ${self.port} only works inside a service: use ${services.<name>.port}"},
		{"services:\n  api: { cmd: api, port: 1 }\ntasks:\n  t: 'curl ${self.url}'", "tasks.t: ${self.url} only works inside a service"},
		{"services:\n  api: { cmd: 'api ${self.port}' }", `service "api" has no port to refer to`},
		{"services:\n  api: { cmd: api, port: 1, url: '${self.url}' }", `the url of "api" can only refer to ports`},
	} {
		wantContains(t, loadErr(t, map[string]string{"orbit.yaml": tc.yaml}), tc.want)
	}
}
