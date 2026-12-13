//go:build !windows

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/supervisor"
	"github.com/JGoterris/orbit/internal/ipc"
)

const mcpProjectYAML = `name: mcpdemo
services:
  api:
    cmd: echo api-up; echo api-oops >&2; sleep 30
    description: the backend
  worker:
    cmd: echo working; sleep 30
    depends_on: [api]
    autostart: false
  web:
    cmd: sleep 30
    port: auto
    url: http://localhost:${self.port}
    autostart: false
groups:
  backend: [api, worker]
tasks:
  greet:
    cmd: echo "hello $ORBIT_TASK"; echo to-stderr >&2; exit 3
    description: says hello
`

// mcpProject writes an orbit.yaml in a new folder, with orbit's state and config dirs of its own.
func mcpProject(t *testing.T, yaml string) string {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "orbit.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// serveProject runs the project the way a daemon does: a supervisor behind the IPC socket.
func serveProject(t *testing.T, root string) *supervisor.Supervisor {
	t.Helper()
	cfg, err := config.LoadConfig(config.LoadOptions{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	sup := supervisor.New(cfg, supervisor.Options{})
	t.Cleanup(sup.Dispose)
	srv := ipc.NewServer(sup, ipc.ServerOptions{Version: "test"})
	if started, err := srv.Start(); err != nil || !started {
		t.Fatalf("server: %v %v", started, err)
	}
	t.Cleanup(srv.Close)
	return sup
}

// mcpClient connects an MCP client to an orbit MCP server for the project at root, in memory.
func mcpClient(t *testing.T, root string) *mcp.ClientSession {
	t.Helper()
	server := newMCPServer(config.LoadOptions{Dir: root})
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

type toolResult struct {
	text       string
	isError    bool
	structured map[string]any
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) toolResult {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	out := toolResult{isError: res.IsError}
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			out.text += tc.Text
		}
	}
	if res.StructuredContent != nil {
		b, _ := json.Marshal(res.StructuredContent)
		json.Unmarshal(b, &out.structured)
	}
	return out
}

func serviceStatus(r toolResult, name string) string {
	services, _ := r.structured["services"].([]any)
	for _, s := range services {
		if m, _ := s.(map[string]any); m["name"] == name {
			status, _ := m["status"].(string)
			return status
		}
	}
	return ""
}

func waitStatus(t *testing.T, sup *supervisor.Supervisor, name string, want supervisor.Status) {
	t.Helper()
	for i := 0; i < 100 && sup.State(name).Status != want; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if got := sup.State(name).Status; got != want {
		t.Fatalf("%s is %s, want %s", name, got, want)
	}
}

func TestMCPListsItsTools(t *testing.T) {
	root := mcpProject(t, mcpProjectYAML)
	cs := mcpClient(t, root)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	readOnly := map[string]bool{}
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		readOnly[tool.Name] = tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	}
	if got := strings.Join(names, ","); got != "logs,overview,reload,restart,run_task,start,status,stop" {
		t.Fatalf("tools = %s", got)
	}
	for name, ro := range readOnly {
		if want := name == "overview" || name == "status" || name == "logs"; ro != want {
			t.Errorf("%s: read-only = %v", name, ro)
		}
	}
	if init := cs.InitializeResult(); init.ServerInfo.Name != "orbit" || !strings.Contains(init.Instructions, "overview") ||
		!strings.Contains(init.Instructions, "Do not stop or restart services you were not asked to touch") {
		t.Fatalf("initialize = %+v", init)
	}
}

// With nothing running, an agent still sees the project, and is told nothing runs.
func TestMCPWithNothingRunning(t *testing.T) {
	root := mcpProject(t, mcpProjectYAML)
	cs := mcpClient(t, root)

	ov := callTool(t, cs, "overview", nil)
	if ov.isError || ov.structured["project"] != "mcpdemo" || ov.structured["running"] != false {
		t.Fatalf("overview = %+v", ov)
	}
	services := map[string]map[string]any{}
	for _, s := range ov.structured["services"].([]any) {
		services[s.(map[string]any)["name"].(string)] = s.(map[string]any)
	}
	if api := services["api"]; api["description"] != "the backend" || api["autostart"] != true || api["type"] != "process" {
		t.Fatalf("api = %v", api)
	}
	web := services["web"]
	port, _ := web["port"].(float64)
	if web["autoPort"] != true || port < config.AutoPortMin || web["url"] != fmt.Sprintf("http://localhost:%d", int(port)) {
		t.Fatalf("web = %v", web)
	}
	if worker := services["worker"]; worker["autostart"] != false || worker["dependsOn"].([]any)[0] != "api" {
		t.Fatalf("worker = %v", worker)
	}
	if g := ov.structured["groups"].([]any)[0].(map[string]any); g["name"] != "backend" {
		t.Fatalf("groups = %v", g)
	}
	if task := ov.structured["tasks"].([]any)[0].(map[string]any); task["name"] != "greet" || task["description"] != "says hello" {
		t.Fatalf("tasks = %v", task)
	}

	st := callTool(t, cs, "status", nil)
	if st.isError || st.structured["running"] != false || serviceStatus(st, "api") != "stopped" {
		t.Fatalf("status = %+v", st)
	}
	if r := callTool(t, cs, "stop", nil); r.isError || !strings.Contains(r.text, "nothing to stop") {
		t.Fatalf("stop = %+v", r)
	}
	if r := callTool(t, cs, "reload", nil); !r.isError || !strings.Contains(r.text, "not running") {
		t.Fatalf("reload = %+v", r)
	}
	if r := callTool(t, cs, "logs", nil); r.isError || !strings.Contains(r.text, "no logs") {
		t.Fatalf("logs = %+v", r)
	}
}

func jsonText(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestMCPDrivesARunningOrbit(t *testing.T) {
	root := mcpProject(t, mcpProjectYAML)
	sup := serveProject(t, root)
	cs := mcpClient(t, root)

	start := callTool(t, cs, "start", map[string]any{"services": []string{"api"}})
	if start.isError || start.structured["ok"] != true || start.structured["startedOrbit"] != nil || serviceStatus(start, "api") != "running" {
		t.Fatalf("start = %+v", start)
	}
	time.Sleep(300 * time.Millisecond) // the log files are tailed

	st := callTool(t, cs, "status", nil)
	if st.structured["running"] != true || serviceStatus(st, "api") != "running" || serviceStatus(st, "worker") != "stopped" {
		t.Fatalf("status = %+v", st)
	}
	if ov := callTool(t, cs, "overview", nil); ov.structured["running"] != true || ov.structured["services"].([]any)[0].(map[string]any)["status"] != "running" {
		t.Fatalf("overview = %+v", ov)
	}

	logsRes := callTool(t, cs, "logs", map[string]any{"services": []string{"api"}})
	if logsRes.isError || !strings.Contains(logsRes.text, "api | api-up") || !strings.Contains(logsRes.text, "api | api-oops") {
		t.Fatalf("logs = %q", logsRes.text)
	}
	grep := callTool(t, cs, "logs", map[string]any{"grep": "OOPS"})
	if strings.Contains(grep.text, "api | api-up\n") || !strings.Contains(grep.text, "api | api-oops\n") {
		t.Fatalf("logs grep = %q", grep.text)
	}

	bad := callTool(t, cs, "start", map[string]any{"services": []string{"wroker"}})
	if !bad.isError || !strings.Contains(bad.text, `did you mean "worker"`) {
		t.Fatalf("unknown service = %+v", bad)
	}

	// of a group, restart restarts what runs and starts the rest
	pid := sup.State("api").Pid
	restart := callTool(t, cs, "restart", map[string]any{"services": []string{"backend"}})
	if restart.isError || restart.structured["ok"] != true || !strings.Contains(restart.text, "restarted: api") ||
		!strings.Contains(restart.text, "started (were not running): worker") {
		t.Fatalf("restart = %+v", restart)
	}
	if sup.State("api").Pid == pid || sup.State("worker").Status != supervisor.Running {
		t.Fatalf("api pid %d → %d, worker %s", pid, sup.State("api").Pid, sup.State("worker").Status)
	}
	if r := callTool(t, cs, "restart", nil); !r.isError {
		t.Fatalf("restart without services = %+v", r)
	}

	stop := callTool(t, cs, "stop", map[string]any{"services": []string{"worker"}})
	if stop.isError || serviceStatus(stop, "worker") != "stopped" {
		t.Fatalf("stop = %+v", stop)
	}
	waitStatus(t, sup, "worker", supervisor.Stopped)
	if sup.State("api").Status != supervisor.Running {
		t.Fatalf("api = %s after stopping worker", sup.State("api").Status)
	}

	// an edit of orbit.yaml is applied by reload, and only then
	if r := callTool(t, cs, "reload", nil); r.isError || r.structured["applied"] != false {
		t.Fatalf("reload with no edits = %+v", r)
	}
	edited := strings.Replace(mcpProjectYAML, "echo working;", "echo working harder;", 1)
	os.WriteFile(filepath.Join(root, "orbit.yaml"), []byte(edited), 0o644)
	reload := callTool(t, cs, "reload", nil)
	if reload.isError || reload.structured["applied"] != true || !strings.Contains(jsonText(reload.structured["changes"]), "worker") {
		t.Fatalf("reload = %+v", reload)
	}

	stopAll := callTool(t, cs, "stop", nil)
	if stopAll.isError || stopAll.structured["ok"] != true {
		t.Fatalf("stop all = %+v", stopAll)
	}
	waitStatus(t, sup, "api", supervisor.Stopped)
}

func TestMCPRunsATask(t *testing.T) {
	root := mcpProject(t, mcpProjectYAML)
	cs := mcpClient(t, root)

	r := callTool(t, cs, "run_task", map[string]any{"task": "greet"})
	// a task that fails is an error for the agent; the exit code is in the text
	if !r.isError || !strings.Contains(r.text, "exit code 3 after ") ||
		!strings.Contains(r.text, "--- stdout\nhello greet\n") || !strings.Contains(r.text, "--- stderr\nto-stderr") {
		t.Fatalf("run_task = %+v", r)
	}
	if r := callTool(t, cs, "run_task", map[string]any{"task": "gret"}); !r.isError || !strings.Contains(r.text, `did you mean "greet"`) {
		t.Fatalf("unknown task = %+v", r)
	}
}

func TestMCPTaskTimesOut(t *testing.T) {
	root := mcpProject(t, "services:\n  a:\n    cmd: sleep 1\ntasks:\n  slow:\n    cmd: echo started; sleep 30\n")
	cs := mcpClient(t, root)
	begin := time.Now()
	r := callTool(t, cs, "run_task", map[string]any{"task": "slow", "timeoutSeconds": 1})
	if time.Since(begin) > 10*time.Second {
		t.Fatalf("the timeout did not kill the task (%s)", time.Since(begin))
	}
	if !r.isError || !strings.Contains(r.text, "killed after the timeout of 1s") || !strings.Contains(r.text, "started") {
		t.Fatalf("run_task = %+v", r)
	}
}

// `project` picks another project, here by its path; a folder without orbit.yaml says how to pick one.
func TestMCPProjectArgument(t *testing.T) {
	root := mcpProject(t, mcpProjectYAML)
	elsewhere := t.TempDir()
	cs := mcpClient(t, elsewhere)
	if r := callTool(t, cs, "overview", nil); !r.isError || !strings.Contains(r.text, "pass `project`") {
		t.Fatalf("overview without a project = %+v", r)
	}
	if r := callTool(t, cs, "overview", map[string]any{"project": root}); r.isError || r.structured["project"] != "mcpdemo" {
		t.Fatalf("overview of %s = %+v", root, r)
	}
}

func TestKeepTail(t *testing.T) {
	if got := keepTail("short", 10); got != "short" {
		t.Fatal(got)
	}
	got := keepTail("line one\nline two\nline three\n", 15)
	if got != "[… 18 earlier bytes cut]\nline three\n" {
		t.Fatalf("%q", got)
	}
}
