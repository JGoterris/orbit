package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/logs"
	"github.com/JGoterris/orbit/internal/core/metrics"
	"github.com/JGoterris/orbit/internal/core/runner"
	"github.com/JGoterris/orbit/internal/core/supervisor"
	"github.com/JGoterris/orbit/internal/core/tasks"
	"github.com/JGoterris/orbit/internal/ipc"
	"github.com/JGoterris/orbit/internal/proc"
	"github.com/JGoterris/orbit/internal/projects"
	"github.com/JGoterris/orbit/internal/state"
)

// `orbit mcp` serves the project to AI agents over the Model Context Protocol, on stdin/stdout. Everything goes
// through the orbit that runs the project, as the CLI does: an agent and the TUI see and drive the same services.
// Nothing here may write to stdout, which is the protocol's.

const mcpInstructions = `orbit runs the local services of this project (processes, containers, docker compose) as orbit.yaml
describes them, in a background daemon shared with the orbit TUI and CLI the user may have open: whatever you do
shows up there, and the user may be watching.

- overview: what the project has (services with their ports and urls, groups, tasks, profiles). Start here.
- status: what is running now, its health and errors; logs: their recent output (grep to search).
- start / stop / restart services or groups (start also starts orbit in the background); run_task runs a task of
  orbit.yaml to completion and returns its output; reload applies edits made to orbit.yaml.
Every tool acts on the project of the folder you work in; ` + "`project`" + ` (a name or a path) picks another one.

- After changing code, a service with ` + "`watch`" + ` restarts by itself: check its status and logs instead of restarting it.
- After editing orbit.yaml, run ` + "`orbit validate`" + ` if you have a shell (exit code 1 lists the errors), then reload.
- Check what depends on a service (overview) before stopping or restarting it.

The stack belongs to the user:
- Do not stop or restart services you were not asked to touch, and leave running what you started unless the user
  asks you to stop it.
- Do not edit orbit.yaml to work around a failing service without saying so: report what the logs show.
- With the orbit CLI, do not pass --profile / --no-profiles (the selection is remembered and changes what the
  user's TUI runs), do not run ` + "`orbit down`" + `, and do not install, upgrade, enable or remove plugins.`

// mcpLogLimit is how many characters of logs or task output a tool returns at most: the end is kept.
const mcpLogLimit = 60_000

// mcpServer is what the tools share: how to load the project they act on by default.
type mcpServer struct {
	opts config.LoadOptions
}

// RunMCP is `orbit mcp`: it serves the project of opts (the folder it was started in, or -p / -c) until stdin closes.
func RunMCP(opts config.LoadOptions) int {
	server := newMCPServer(opts)
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		errorln(err.Error())
		return 1
	}
	return 0
}

func boolPtr(b bool) *bool { return &b }

func newMCPServer(opts config.LoadOptions) *mcp.Server {
	s := &mcpServer{opts: opts}
	server := mcp.NewServer(&mcp.Implementation{Name: "orbit", Title: "orbit", Version: Version},
		&mcp.ServerOptions{Instructions: mcpInstructions})
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "overview",
		Title:       "Project overview",
		Description: "The project orbit manages: its services (type, port, url, dependencies, whether they start by themselves and their current status), groups of services, tasks and profiles.",
		Annotations: readOnly,
	}, s.overview)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "status",
		Title:       "Service status",
		Description: "The state of each service: stopped, waiting, starting, running, healthy, unhealthy, exited, crashed or failed, with its pid, uptime, health, last error and memory.",
		Annotations: readOnly,
	}, s.status)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "logs",
		Title:       "Service logs",
		Description: "Recent output of services (all of them when none is given), oldest first, one `service | line` per line. grep keeps the lines that match a case-insensitive regular expression, searched over a longer stretch of the logs.",
		Annotations: readOnly,
	}, s.logs)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "start",
		Title:       "Start services",
		Description: "Start services or groups, and the services they depend on, and wait until they are ready. With none, start the ones orbit.yaml starts by default. orbit is started in the background when it is not running.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	}, s.start)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "stop",
		Title:       "Stop services",
		Description: "Stop services or groups, and the services that depend on them. With none, stop everything: only when the user asks for it.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	}, s.stop)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "restart",
		Title:       "Restart services",
		Description: "Restart services or groups (starting any that are not running) and wait until they are ready.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(false)},
	}, s.restart)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "run_task",
		Title:       "Run a task",
		Description: "Run a task of orbit.yaml (see overview) to completion, after starting the services it depends on, and return its exit code and output.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, s.runTask)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "reload",
		Title:       "Apply orbit.yaml",
		Description: "Apply the edits made to orbit.yaml (and orbit.local.yaml) to the running orbit: only the services that changed are restarted. Returns what changed.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	}, s.reload)
	return server
}

// ------------------------------------------------------------------ the project

// load is the project a tool acts on: the one named by project, or the default one. As with the CLI, an orbit.yaml
// that does not load falls back to the orbit that runs the project, with the configuration it loaded.
func (s *mcpServer) load(project string) (*config.OrbitConfig, error) {
	opts := s.opts
	if project = strings.TrimSpace(project); project != "" {
		t, err := ResolveProject(project)
		if err != nil {
			return nil, err
		}
		opts.Dir, opts.File = t.Root, ""
	}
	cfg, err := config.LoadConfig(opts)
	if err == nil {
		for _, notice := range cfg.LoadNotices() {
			fmt.Fprintln(os.Stderr, "orbit: "+notice)
		}
		return cfg, nil
	}
	from := opts.Dir
	if opts.File != "" {
		if abs, aerr := filepath.Abs(opts.File); aerr == nil {
			from = filepath.Dir(abs)
		}
	}
	if running := RunningAt(from); running != nil {
		return running, nil
	}
	if strings.Contains(err.Error(), "no orbit.yaml") {
		return nil, fmt.Errorf("%v; pass `project` with the name or path of one%s", err, knownProjects())
	}
	return nil, err
}

// knownProjects lists the projects orbit remembers or runs, for an agent that has to pick one.
func knownProjects() string {
	seen := map[string]bool{}
	var names []string
	for _, o := range ipc.Running() {
		if o.Config != nil && !seen[o.Config.Root] {
			seen[o.Config.Root] = true
			names = append(names, fmt.Sprintf("%s (%s, running)", o.Config.Name, o.Config.Root))
		}
	}
	for _, p := range projects.Read() {
		if !seen[p.Path] {
			seen[p.Path] = true
			names = append(names, fmt.Sprintf("%s (%s)", p.Name, p.Path))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return ": " + strings.Join(names, ", ")
}

// served is the running orbit of cfg and the configuration it loaded (the names a tool may use), or nil.
func served(cfg *config.OrbitConfig) (*ipc.Client, *config.OrbitConfig) {
	client := connectIPC(cfg)
	if client == nil {
		return nil, cfg
	}
	hello, err := client.Hello(2 * time.Second)
	if err != nil {
		client.Close()
		return nil, cfg
	}
	return client, hello.Config
}

// ensureServed is served, starting an orbit daemon for the project when nothing runs it.
func ensureServed(cfg *config.OrbitConfig) (client *ipc.Client, known *config.OrbitConfig, startedDaemon bool, err error) {
	if client, known = served(cfg); client != nil {
		return client, known, false, nil
	}
	if err := ipc.EnsureDaemon(cfg); err != nil {
		return nil, nil, false, err
	}
	if client, known = served(cfg); client == nil {
		return nil, nil, false, errors.New("orbit was started in the background but does not answer")
	}
	return client, known, true, nil
}

func checkTargets(cfg *config.OrbitConfig, names []string) error {
	if n, bad := unknownTargets(cfg, names); bad {
		msg := fmt.Sprintf("unknown service or group %q", n)
		if s := config.Suggest(n, append(append([]string{}, cfg.Order...), cfg.GroupOrder...)); s != "" {
			msg += fmt.Sprintf(" (did you mean %q?)", s)
		}
		return errors.New(msg)
	}
	return nil
}

// ------------------------------------------------------------------ overview

type mcpProjectIn struct {
	Project string `json:"project,omitempty" jsonschema:"name or path of the orbit project; default: the project of the folder the agent works in"`
}

type mcpService struct {
	Name        string         `json:"name"`
	Type        string         `json:"type"`
	Description string         `json:"description,omitempty"`
	Port        int            `json:"port,omitempty"`
	AutoPort    bool           `json:"autoPort,omitempty" jsonschema:"orbit picked the port (port: auto)"`
	Ports       map[string]int `json:"ports,omitempty" jsonschema:"every port of a service that has several, by name; port is the first one"`
	URL         string         `json:"url,omitempty"`
	DependsOn   []string       `json:"dependsOn,omitempty"`
	Autostart   bool           `json:"autostart" jsonschema:"started by start without services"`
	Oneshot     bool           `json:"oneshot,omitempty" jsonschema:"a job that runs to completion (exited means it finished OK)"`
	Watch       bool           `json:"watch,omitempty" jsonschema:"restarted by orbit when its files change"`
	Status      string         `json:"status,omitempty"`
}

type mcpGroup struct {
	Name     string   `json:"name"`
	Services []string `json:"services"`
}

type mcpTask struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Cmd         string   `json:"cmd"`
	DependsOn   []string `json:"dependsOn,omitempty"`
}

type mcpOverview struct {
	Project           string       `json:"project"`
	Root              string       `json:"root"`
	ConfigFile        string       `json:"configFile,omitempty"`
	Worktree          string       `json:"worktree,omitempty" jsonschema:"the linked git worktree the project lives in: its services are a copy of the main ones"`
	Running           bool         `json:"running" jsonschema:"an orbit (daemon or TUI) runs the project"`
	Profiles          []string     `json:"activeProfiles,omitempty"`
	AvailableProfiles []string     `json:"availableProfiles,omitempty"`
	Services          []mcpService `json:"services"`
	Groups            []mcpGroup   `json:"groups,omitempty"`
	Tasks             []mcpTask    `json:"tasks,omitempty"`
}

func (s *mcpServer) overview(_ context.Context, _ *mcp.CallToolRequest, in mcpProjectIn) (*mcp.CallToolResult, mcpOverview, error) {
	cfg, err := s.load(in.Project)
	if err != nil {
		return nil, mcpOverview{}, err
	}
	statuses := map[string]string{}
	client, known := served(cfg)
	if client != nil {
		defer client.Close()
		cfg = known // the services that run are the ones of the running orbit
		var states []supervisor.ServiceState
		if client.CallWithin(10*time.Second, ipc.MethodSnapshot, nil, &states) == nil {
			for _, st := range states {
				statuses[st.Name] = string(st.Status)
			}
		}
	}
	out := mcpOverview{Project: cfg.Name, Root: cfg.Root, ConfigFile: cfg.File, Running: client != nil,
		Profiles: cfg.Profiles, Services: []mcpService{}}
	if cfg.Worktree != nil {
		out.Worktree = cfg.Worktree.Name
	}
	for _, p := range cfg.AvailableProfiles {
		out.AvailableProfiles = append(out.AvailableProfiles, p.Name)
	}
	for _, name := range cfg.Order {
		svc := cfg.Services[name]
		out.Services = append(out.Services, mcpService{Name: name, Type: string(svc.Type), Description: svc.Description,
			Port: svc.Port, AutoPort: svc.AutoPort, Ports: namedPorts(svc), URL: svc.URL, DependsOn: svc.DependsOn, Autostart: svc.Autostart,
			Oneshot: svc.Oneshot, Watch: svc.Watch != nil, Status: statuses[name]})
	}
	for _, g := range cfg.GroupOrder {
		out.Groups = append(out.Groups, mcpGroup{Name: g, Services: cfg.Groups[g]})
	}
	for _, t := range cfg.TaskOrder {
		task := cfg.Tasks[t]
		out.Tasks = append(out.Tasks, mcpTask{Name: t, Description: task.Description, Cmd: task.Cmd, DependsOn: task.DependsOn})
	}
	return nil, out, nil
}

// ------------------------------------------------------------------ status

type mcpServiceState struct {
	Name      string         `json:"name"`
	Status    string         `json:"status"`
	Pid       int            `json:"pid,omitempty"`
	Container string         `json:"container,omitempty"`
	Uptime    string         `json:"uptime,omitempty"`
	Port      int            `json:"port,omitempty"`
	Ports     map[string]int `json:"ports,omitempty" jsonschema:"every port of a service that has several, by name"`
	URL       string         `json:"url,omitempty"`
	Health    string         `json:"health,omitempty"`
	Error     string         `json:"error,omitempty"`
	ExitCode  *int           `json:"exitCode,omitempty"`
	Restarts  int            `json:"restarts,omitempty"`
	WaitingOn []string       `json:"waitingOn,omitempty"`
	Watch     string         `json:"watch,omitempty" jsonschema:"active, paused or pending, for a service with watch"`
	Memory    string         `json:"memory,omitempty"`
	Adopted   bool           `json:"adopted,omitempty" jsonschema:"a container that was already running: stopping orbit leaves it running"`
}

type mcpStatus struct {
	Project  string            `json:"project"`
	Running  bool              `json:"running" jsonschema:"an orbit (daemon or TUI) runs the project; when false every service is stopped"`
	Services []mcpServiceState `json:"services"`
}

// namedPorts are the ports of a service that has several, by name; nil otherwise.
func namedPorts(svc *config.ServiceConfig) map[string]int {
	if len(svc.NamedPorts) == 0 {
		return nil
	}
	out := map[string]int{}
	for _, p := range svc.NamedPorts {
		out[p.Name] = p.Port
	}
	return out
}

func serviceStates(cfg *config.OrbitConfig, states []supervisor.ServiceState) []mcpServiceState {
	now := time.Now().UnixMilli()
	out := []mcpServiceState{}
	for _, st := range states {
		up := st.Pid != 0 || st.ContainerID != ""
		s := mcpServiceState{Name: st.Name, Status: string(st.Status), Pid: st.Pid, Health: st.Health, Error: st.Error,
			ExitCode: st.ExitCode, Restarts: st.Restarts, WaitingOn: st.WaitingOn, Watch: st.Watch, Adopted: st.Adopted}
		if svc := cfg.Services[st.Name]; svc != nil {
			s.Port, s.Ports, s.URL = svc.Port, namedPorts(svc), svc.URL
			if svc.Type == config.TypeDocker && up {
				s.Container = runner.ContainerName(cfg.Scope(), st.Name)
			}
		}
		if st.StartedAt != 0 && up {
			s.Uptime = age(now - st.StartedAt)
			if len(st.Mem) > 0 {
				s.Memory = metrics.FormatBytes(st.Mem[len(st.Mem)-1])
			}
		}
		out = append(out, s)
	}
	return out
}

func (s *mcpServer) status(_ context.Context, _ *mcp.CallToolRequest, in mcpProjectIn) (*mcp.CallToolResult, mcpStatus, error) {
	cfg, err := s.load(in.Project)
	if err != nil {
		return nil, mcpStatus{}, err
	}
	client, known := served(cfg)
	if client == nil {
		out := mcpStatus{Project: cfg.Name, Services: []mcpServiceState{}}
		for _, name := range cfg.Order {
			out.Services = append(out.Services, mcpServiceState{Name: name, Status: string(supervisor.Stopped),
				Port: cfg.Services[name].Port, Ports: namedPorts(cfg.Services[name]), URL: cfg.Services[name].URL})
		}
		return nil, out, nil
	}
	defer client.Close()
	var states []supervisor.ServiceState
	if err := client.CallWithin(10*time.Second, ipc.MethodSnapshot, nil, &states); err != nil {
		return nil, mcpStatus{}, err
	}
	return nil, mcpStatus{Project: known.Name, Running: true, Services: serviceStates(known, states)}, nil
}

// snapshot is the state of names after a start, stop or restart.
func snapshot(client *ipc.Client, cfg *config.OrbitConfig, names []string) []mcpServiceState {
	var states []supervisor.ServiceState
	if client.CallWithin(10*time.Second, ipc.MethodSnapshot, nil, &states) != nil {
		return []mcpServiceState{}
	}
	if len(names) > 0 {
		want := map[string]bool{}
		for _, n := range expand(cfg, names) {
			want[n] = true
		}
		kept := states[:0]
		for _, st := range states {
			if want[st.Name] {
				kept = append(kept, st)
			}
		}
		states = kept
	}
	return serviceStates(cfg, states)
}

// ------------------------------------------------------------------ logs

type mcpLogsIn struct {
	Project  string   `json:"project,omitempty" jsonschema:"name or path of the orbit project; default: the project of the folder the agent works in"`
	Services []string `json:"services,omitempty" jsonschema:"services or groups; default: all"`
	Lines    int      `json:"lines,omitempty" jsonschema:"how many lines to return at most (default 100, at most 2000)"`
	Grep     string   `json:"grep,omitempty" jsonschema:"only the lines that match this case-insensitive regular expression"`
}

func (s *mcpServer) logs(ctx context.Context, _ *mcp.CallToolRequest, in mcpLogsIn) (*mcp.CallToolResult, any, error) {
	cfg, err := s.load(in.Project)
	if err != nil {
		return nil, nil, err
	}
	lines := in.Lines
	if lines <= 0 {
		lines = 100
	}
	lines = min(lines, 2000)
	// a search looks further back than what it returns
	fetch := lines
	if in.Grep != "" {
		fetch = max(lines, 5000)
	}
	client, known := served(cfg)
	if client != nil {
		defer client.Close()
		cfg = known
	}
	if err := checkTargets(cfg, in.Services); err != nil {
		return nil, nil, err
	}
	targets := cfg.Order
	if len(in.Services) > 0 {
		targets = expand(cfg, in.Services)
	}
	var history []logs.Line
	if client != nil {
		if history, err = liveHistory(client, targets, fetch); err != nil {
			return nil, nil, err
		}
	} else {
		history = storedLogs(ctx, cfg, targets, fetch)
	}
	keep := logs.Matcher(in.Grep)
	var picked []logs.Line
	for _, l := range history {
		if keep(l) {
			picked = append(picked, l)
		}
	}
	if len(picked) > lines {
		picked = picked[len(picked)-lines:]
	}
	var b strings.Builder
	if client == nil {
		b.WriteString("(orbit is not running this project: these are the logs of the last run)\n")
	}
	for _, l := range picked {
		b.WriteString(l.Service)
		b.WriteString(" | ")
		if l.Stream == logs.System {
			b.WriteString("» ")
		}
		b.WriteString(l.Text)
		b.WriteByte('\n')
	}
	if len(picked) == 0 {
		if in.Grep != "" {
			b.WriteString("no line matches\n")
		} else {
			b.WriteString("no logs\n")
		}
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: keepTail(b.String(), mcpLogLimit)}}}, nil, nil
}

// storedLogs are the logs of services when no orbit runs the project: the log files of the processes, and what docker
// keeps of the containers. Each service comes whole, one after the other.
func storedLogs(ctx context.Context, cfg *config.OrbitConfig, targets []string, n int) []logs.Line {
	dir := state.Dir(cfg)
	var out []logs.Line
	add := func(service string, stream logs.Stream, raw string) {
		out = append(out, logs.Line{Service: service, Stream: stream, Text: logs.CleanLine(raw)})
	}
	for _, name := range targets {
		svc := cfg.Services[name]
		switch svc.Type {
		case config.TypeExternal:
		case config.TypeProcess:
			files := state.Files(dir, name)
			outl, errl := readBalancedProcessLogs(files, n)
			for _, l := range outl {
				add(name, logs.Stdout, l)
			}
			for _, l := range errl {
				add(name, logs.Stderr, l)
			}
		case config.TypeDocker, config.TypeCompose:
			argv := []string{"docker", "logs", "--tail", fmt.Sprint(n), runner.ContainerName(cfg.Scope(), name)}
			if svc.Type != config.TypeDocker {
				argv = []string{"docker", "compose", "-f", svc.ComposeFile}
				if svc.ComposeProject != "" {
					argv = append(argv, "-p", svc.ComposeProject)
				}
				argv = append(argv, "logs", "--no-color", "--no-log-prefix", "--tail", fmt.Sprint(n), svc.ComposeService)
			}
			res := proc.ExecContext(ctx, argv, proc.Options{Timeout: 15 * time.Second})
			if res.Code != 0 {
				continue // no container (never started, or removed): nothing to show
			}
			for _, l := range strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n") {
				if l != "" {
					add(name, logs.Stdout, l)
				}
			}
			for _, l := range strings.Split(strings.TrimRight(res.Stderr, "\n"), "\n") {
				if l != "" {
					add(name, logs.Stderr, l)
				}
			}
		default:
			// plugin service types do not store docker/file logs offline
		}
	}
	return out
}

// keepTail cuts s to its last max bytes, at a line start (or UTF-8 rune boundary), saying so.
func keepTail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	start := len(s) - max
	for start < len(s) && (s[start]&0xC0) == 0x80 {
		start++
	}
	cut := s[start:]
	if i := strings.IndexByte(cut, '\n'); i >= 0 {
		cut = cut[i+1:]
	}
	return fmt.Sprintf("[… %d earlier bytes cut]\n%s", len(s)-len(cut), cut)
}

// ------------------------------------------------------------------ start / stop / restart

type mcpServicesIn struct {
	Project  string   `json:"project,omitempty" jsonschema:"name or path of the orbit project; default: the project of the folder the agent works in"`
	Services []string `json:"services,omitempty" jsonschema:"services or groups"`
}

type mcpRestartIn struct {
	Project  string   `json:"project,omitempty" jsonschema:"name or path of the orbit project; default: the project of the folder the agent works in"`
	Services []string `json:"services" jsonschema:"services or groups to restart"`
}

type mcpControl struct {
	OK            bool              `json:"ok" jsonschema:"every service became ready (start, restart) or was stopped"`
	Message       string            `json:"message"`
	StartedDaemon bool              `json:"startedOrbit,omitempty" jsonschema:"orbit was not running and was started in the background"`
	Services      []mcpServiceState `json:"services"`
}

func (s *mcpServer) start(ctx context.Context, _ *mcp.CallToolRequest, in mcpServicesIn) (*mcp.CallToolResult, mcpControl, error) {
	cfg, err := s.load(in.Project)
	if err != nil {
		return nil, mcpControl{}, err
	}
	// a name is checked before anything is started for it
	if client, known := served(cfg); client != nil {
		client.Close()
		cfg = known
	}
	if err := checkTargets(cfg, in.Services); err != nil {
		return nil, mcpControl{}, err
	}
	client, known, started, err := ensureServed(cfg)
	if err != nil {
		return nil, mcpControl{}, err
	}
	defer client.Close()
	var res struct {
		OK bool `json:"ok"`
	}
	if len(in.Services) > 0 {
		err = client.CallContext(ctx, ipc.MethodStart, map[string]any{"services": in.Services}, &res)
	} else {
		err = client.CallContext(ctx, ipc.MethodStartAll, nil, &res)
	}
	if err != nil {
		return nil, mcpControl{}, err
	}
	out := mcpControl{OK: res.OK, StartedDaemon: started, Services: snapshot(client, known, in.Services)}
	label := "the services that start by default"
	if len(in.Services) > 0 {
		label = strings.Join(in.Services, ", ")
	}
	if res.OK {
		out.Message = "started: " + label
	} else {
		out.Message = label + ": some did not become ready; see their error, and the logs tool"
	}
	return nil, out, nil
}

func (s *mcpServer) stop(ctx context.Context, _ *mcp.CallToolRequest, in mcpServicesIn) (*mcp.CallToolResult, mcpControl, error) {
	cfg, err := s.load(in.Project)
	if err != nil {
		return nil, mcpControl{}, err
	}
	client, known := served(cfg)
	if err := checkTargets(known, in.Services); err != nil {
		if client != nil {
			client.Close()
		}
		return nil, mcpControl{}, err
	}
	if client == nil {
		return nil, mcpControl{OK: true, Message: "orbit is not running this project: nothing to stop", Services: []mcpServiceState{}}, nil
	}
	defer client.Close()
	if len(in.Services) > 0 {
		err = client.CallContext(ctx, ipc.MethodStop, map[string]any{"services": in.Services}, nil)
	} else {
		err = client.CallContext(ctx, ipc.MethodStopAll, nil, nil)
	}
	if err != nil {
		return nil, mcpControl{}, err
	}
	label := "all services"
	if len(in.Services) > 0 {
		label = strings.Join(in.Services, ", ")
	}
	return nil, mcpControl{OK: true, Message: "stopped: " + label, Services: snapshot(client, known, in.Services)}, nil
}

func (s *mcpServer) restart(ctx context.Context, _ *mcp.CallToolRequest, in mcpRestartIn) (*mcp.CallToolResult, mcpControl, error) {
	if len(in.Services) == 0 {
		return nil, mcpControl{}, errors.New("restart needs at least one service or group")
	}
	cfg, err := s.load(in.Project)
	if err != nil {
		return nil, mcpControl{}, err
	}
	if client, known := served(cfg); client != nil {
		client.Close()
		cfg = known
	}
	if err := checkTargets(cfg, in.Services); err != nil {
		return nil, mcpControl{}, err
	}
	client, known, started, err := ensureServed(cfg)
	if err != nil {
		return nil, mcpControl{}, err
	}
	defer client.Close()
	var res struct {
		OK       bool     `json:"ok"`
		Services []string `json:"services"`
	}
	if err := client.CallContext(ctx, ipc.MethodRestart, map[string]any{"services": in.Services}, &res); err != nil {
		return nil, mcpControl{}, err
	}
	// what was not running is started: after a restart, the services run
	var down []string
	for _, n := range expand(known, in.Services) {
		up := false
		for _, r := range res.Services {
			up = up || r == n
		}
		if !up {
			down = append(down, n)
		}
	}
	ok := res.OK
	if len(down) > 0 {
		var startRes struct {
			OK bool `json:"ok"`
		}
		if err := client.CallContext(ctx, ipc.MethodStart, map[string]any{"services": down}, &startRes); err != nil {
			return nil, mcpControl{}, err
		}
		ok = ok && startRes.OK
	}
	var parts []string
	if len(res.Services) > 0 {
		parts = append(parts, "restarted: "+strings.Join(res.Services, ", "))
	}
	if len(down) > 0 {
		parts = append(parts, "started (were not running): "+strings.Join(down, ", "))
	}
	msg := strings.Join(parts, "; ")
	if !ok {
		msg += "; some did not become ready: see their error, and the logs tool"
	}
	return nil, mcpControl{OK: ok, Message: msg, StartedDaemon: started, Services: snapshot(client, known, in.Services)}, nil
}

// ------------------------------------------------------------------ run_task

type mcpTaskIn struct {
	Project        string   `json:"project,omitempty" jsonschema:"name or path of the orbit project; default: the project of the folder the agent works in"`
	Task           string   `json:"task" jsonschema:"name of the task (see overview)"`
	Args           []string `json:"args,omitempty" jsonschema:"arguments passed on to the task, as after -- in orbit run"`
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty" jsonschema:"kill the task after this long (default 600)"`
}

type mcpTaskOut struct {
	Task     string `json:"task"`
	ExitCode int    `json:"exitCode"`
	TimedOut bool   `json:"timedOut,omitempty"`
	Duration string `json:"duration"`
}

func (s *mcpServer) runTask(ctx context.Context, _ *mcp.CallToolRequest, in mcpTaskIn) (*mcp.CallToolResult, mcpTaskOut, error) {
	cfg, err := s.load(in.Project)
	if err != nil {
		return nil, mcpTaskOut{}, err
	}
	task := cfg.Tasks[in.Task]
	if task == nil {
		msg := fmt.Sprintf("unknown task %q", in.Task)
		if sg := config.Suggest(in.Task, cfg.TaskOrder); sg != "" {
			msg += fmt.Sprintf(" (did you mean %q?)", sg)
		} else if len(cfg.TaskOrder) > 0 {
			msg += " (tasks: " + strings.Join(cfg.TaskOrder, ", ") + ")"
		} else {
			msg += " (orbit.yaml has no tasks)"
		}
		return nil, mcpTaskOut{}, errors.New(msg)
	}
	var notes strings.Builder
	if len(task.DependsOn) > 0 {
		client, _, started, err := ensureServed(cfg)
		if err != nil {
			return nil, mcpTaskOut{}, err
		}
		if started {
			notes.WriteString("orbit was started in the background\n")
		}
		var res struct {
			OK bool `json:"ok"`
		}
		err = client.CallContext(ctx, ipc.MethodStart, map[string]any{"services": task.DependsOn}, &res)
		client.Close()
		if err != nil {
			return nil, mcpTaskOut{}, err
		}
		if !res.OK {
			return nil, mcpTaskOut{}, fmt.Errorf("%s needs %s, and some did not become ready: see the status and logs tools",
				in.Task, strings.Join(task.DependsOn, ", "))
		}
	}
	spec, err := tasks.Command(task, in.Args)
	if err != nil {
		return nil, mcpTaskOut{}, err
	}
	timeout := 600 * time.Second
	if in.TimeoutSeconds > 0 {
		timeout = time.Duration(in.TimeoutSeconds) * time.Second
	}
	begin := time.Now()
	// in its own session, with no stdin: what would prompt fails instead of hanging, and a timeout kills it whole
	res := proc.ExecContext(ctx, spec.Argv, proc.Options{Dir: spec.Cwd, Env: proc.EnvList(spec.Env), Timeout: timeout,
		Detached: true, Verbatim: spec.Verbatim})
	took := time.Since(begin)
	out := mcpTaskOut{Task: in.Task, ExitCode: res.Code, Duration: took.Round(time.Millisecond).String()}
	out.TimedOut = res.Code != 0 && took >= timeout && ctx.Err() == nil
	fmt.Fprintf(&notes, "exit code %d after %s", res.Code, out.Duration)
	if out.TimedOut {
		fmt.Fprintf(&notes, " (killed after the timeout of %s)", timeout)
	}
	notes.WriteString("\n")
	if strings.TrimSpace(res.Stdout) != "" {
		notes.WriteString("--- stdout\n" + keepTail(res.Stdout, mcpLogLimit/2))
		if !strings.HasSuffix(res.Stdout, "\n") {
			notes.WriteString("\n")
		}
	}
	if strings.TrimSpace(res.Stderr) != "" {
		notes.WriteString("--- stderr\n" + keepTail(res.Stderr, mcpLogLimit/2))
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: notes.String()}}, IsError: res.Code != 0}, out, nil
}

// ------------------------------------------------------------------ reload

type mcpReload struct {
	Applied bool     `json:"applied" jsonschema:"false when orbit.yaml had nothing new"`
	Changes []string `json:"changes"`
}

func (s *mcpServer) reload(ctx context.Context, _ *mcp.CallToolRequest, in mcpProjectIn) (*mcp.CallToolResult, mcpReload, error) {
	cfg, err := s.load(in.Project)
	if err != nil {
		return nil, mcpReload{}, err
	}
	client := connectIPC(cfg)
	if client == nil {
		return nil, mcpReload{}, errors.New("orbit is not running this project: there is nothing to reload, it reads orbit.yaml when it starts")
	}
	defer client.Close()
	var res struct {
		Diff config.ConfigDiff `json:"diff"`
	}
	if err := client.CallContext(ctx, ipc.MethodReload, nil, &res); err != nil {
		return nil, mcpReload{}, err
	}
	changes := res.Diff.Describe()
	if changes == nil {
		changes = []string{}
	}
	return nil, mcpReload{Applied: !res.Diff.IsEmpty(), Changes: changes}, nil
}
