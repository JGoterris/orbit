package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/logs"
	"github.com/JGoterris/orbit/internal/core/metrics"
	"github.com/JGoterris/orbit/internal/core/supervisor"
	"github.com/JGoterris/orbit/internal/ipc"
)

const notRunning = "orbit is not running for this project (open it with `orbit`, or `orbit up -d` in the background)"

// connectIPC connects to the orbit that has this project open (TUI, `orbit up` or daemon), if any.
func connectIPC(cfg *config.OrbitConfig) *ipc.Client {
	dir := ipc.ServedDir(cfg)
	if dir == "" {
		return nil
	}
	c, err := ipc.Connect(ipc.SocketPath(dir), 500*time.Millisecond)
	if err != nil {
		return nil
	}
	return c
}

// RunningConfig is the config of the orbit serving the project of file, or nil.
func RunningConfig(file string) *config.OrbitConfig {
	client := connectIPC(&config.OrbitConfig{Root: filepath.Dir(file)})
	if client == nil {
		return nil
	}
	defer client.Close()
	hello, err := client.Hello(2 * time.Second)
	if err != nil {
		return nil
	}
	return hello.Config
}

func age(ms int64) string {
	s := max(0, (ms+500)/1000)
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	}
	return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
}

// statusDetail is the DETAIL column of `orbit status`: the error or health of a service, and for a oneshot task
// how long it took once done, or that it is one while there is nothing else to say.
func statusDetail(s supervisor.ServiceState) string {
	switch {
	case s.Error != "":
		return s.Error
	case s.Health != "":
		return s.Health
	case s.Oneshot && s.Status == supervisor.Exited && s.StartedAt != 0 && s.StoppedAt >= s.StartedAt:
		if ms := s.StoppedAt - s.StartedAt; ms < 10_000 {
			return fmt.Sprintf("took %.1fs", float64(ms)/1000)
		}
		return "took " + age(s.StoppedAt-s.StartedAt)
	case s.Oneshot:
		return "task"
	}
	return ""
}

// RunStatus shows the state of the services of an orbit that is running (`orbit status`).
func RunStatus(cfg *config.OrbitConfig, asJSON bool) int {
	client := connectIPC(cfg)
	if client == nil {
		if asJSON {
			b, _ := json.Marshal(map[string]any{"running": false, "project": cfg.Name, "services": []any{}})
			fmt.Println(string(b))
		} else {
			fmt.Fprintln(os.Stderr, dim(notRunning))
		}
		return 1
	}
	defer client.Close()
	var services []supervisor.ServiceState
	if err := client.CallWithin(10*time.Second, ipc.MethodSnapshot, nil, &services); err != nil {
		errorln(err.Error())
		return 1
	}
	if asJSON {
		b, _ := json.MarshalIndent(map[string]any{"running": true, "project": cfg.Name, "services": services}, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	now := time.Now().UnixMilli()
	memOf := func(s supervisor.ServiceState) string {
		// a service that is down keeps its last sample: it is not using that memory any more
		if len(s.Mem) == 0 || s.StartedAt == 0 || (s.Pid == 0 && s.ContainerID == "") {
			return ""
		}
		out := metrics.FormatBytes(s.Mem[len(s.Mem)-1])
		if r := s.Resources; r != nil {
			if r.MemLimit > 0 {
				out += "/" + metrics.FormatBytes(float64(r.MemLimit))
			}
			if r.Level == "over" {
				out += " !"
			}
			if r.Leak != nil {
				out += " ↗"
			}
		}
		return out
	}
	header := []string{"SERVICE", "STATUS", "PID", "UP", "MEM", "PORTS", "DETAIL"}
	var rows [][]string
	for _, s := range services {
		pid, up := "", ""
		if s.Pid != 0 {
			pid = fmt.Sprint(s.Pid)
		}
		if s.StartedAt != 0 && (s.Pid != 0 || s.ContainerID != "") {
			up = age(now - s.StartedAt)
		}
		text, _ := statusText(s)
		ports := ""
		if svc := cfg.Services[s.Name]; svc != nil {
			ports = svc.PortsText()
		}
		rows = append(rows, []string{s.Name, text, pid, up, memOf(s), ports, statusDetail(s)})
	}
	widths := make([]int, len(header))
	for i, h := range header {
		widths[i] = len(h)
		for _, r := range rows {
			widths[i] = max(widths[i], cellWidth(r[i]))
		}
	}
	cells := make([]string, len(header))
	for i, h := range header {
		cells[i] = padEnd(h, widths[i])
	}
	fmt.Println(bold(strings.TrimRight(strings.Join(cells, "  "), " ")))
	for i, r := range rows {
		out := make([]string, len(r))
		for j, v := range r {
			out[j] = padEnd(v, widths[j])
			if j == 1 {
				if _, paint := statusText(services[i]); paint != nil {
					out[j] = paint(out[j])
				}
			}
		}
		fmt.Println(strings.TrimRight(strings.Join(out, "  "), " "))
	}
	return 0
}

func printDiff(diff config.ConfigDiff) {
	for _, line := range diff.Describe() {
		paint := cyan
		switch {
		case strings.HasPrefix(line, "+"):
			paint = green
		case strings.HasPrefix(line, "-"):
			paint = red
		case strings.HasPrefix(line, "!"):
			paint = yellow
		}
		fmt.Printf("  %s\n", paint(line))
	}
}

// runReload is `orbit ctl reload`: the running orbit re-reads orbit.yaml and applies the difference. With
// sendConfig (a --profile was given) it applies the configuration loaded here instead, which is how the profiles of
// a running orbit change.
func runReload(cfg *config.OrbitConfig, sendConfig bool) int {
	client := connectIPC(cfg)
	if client == nil {
		errorln(notRunning)
		return 1
	}
	defer client.Close()
	var res struct {
		Diff config.ConfigDiff `json:"diff"`
	}
	var params any
	if sendConfig {
		profs := cfg.Profiles
		if profs == nil {
			profs = []string{}
		}
		params = map[string]any{"profiles": profs}
	}
	if err := client.Call(ipc.MethodReload, params, &res); err != nil {
		errorln(err.Error())
		return 1
	}
	if res.Diff.IsEmpty() {
		fmt.Println(dim("orbit.yaml: nothing to apply"))
	} else {
		fmt.Println(green("orbit.yaml applied"))
		printDiff(res.Diff)
	}
	return 0
}

var ctlActions = []string{"start", "stop", "restart", "toggle"}

// RunCtl drives the services of a running orbit (`orbit ctl <action> [service or group…]`).
func RunCtl(cfg *config.OrbitConfig, args []string, sendConfig bool) int {
	var action string
	var names []string
	if len(args) > 0 {
		action, names = args[0], args[1:]
	}
	if action == "reload" {
		if len(names) > 0 {
			errorln("usage: orbit ctl reload")
			return 1
		}
		return runReload(cfg, sendConfig)
	}
	if action == "watch" || action == "clear" {
		return runCtlService(cfg, action, names)
	}
	if action == "" || !slices.Contains(ctlActions, action) {
		errorln(fmt.Sprintf("usage: orbit ctl <%s|watch|clear|reload> [service or group…]", strings.Join(ctlActions, "|")))
		return 1
	}
	if len(names) == 0 && action != "start" && action != "stop" {
		errorln(action + " needs at least one service or group")
		return 1
	}
	client := connectIPC(cfg)
	// the names are the ones of the orbit that runs, which may differ from orbit.yaml (broken, or edited and not applied)
	known := cfg
	if client != nil {
		hello, err := client.Hello(2 * time.Second)
		if err != nil {
			client.Close()
			errorln(err.Error())
			return 1
		}
		known = hello.Config
	}
	if n, bad := unknownTargets(known, names); bad {
		if client != nil {
			client.Close()
		}
		errorln(fmt.Sprintf("unknown service or group %q", n))
		return 1
	}
	if client == nil && action != "stop" {
		// starting something with nothing running: start the daemon in the background, as `orbit up -d` does
		if err := ipc.EnsureDaemon(cfg); err != nil {
			errorln(err.Error())
			return 1
		}
		fmt.Println(dim("started orbit in the background"))
		client = connectIPC(cfg)
	}
	if client == nil {
		errorln(notRunning)
		return 1
	}
	defer client.Close()
	var res struct {
		OK       bool      `json:"ok"`
		Services *[]string `json:"services"`
	}
	var err error
	if len(names) > 0 {
		err = client.Call(action, map[string]any{"services": names}, &res)
	} else if action == "start" {
		err = client.Call(ipc.MethodStartAll, nil, &res)
	} else {
		err = client.Call(ipc.MethodStopAll, nil, &res)
	}
	if err != nil {
		errorln(err.Error())
		return 1
	}
	label := "all services"
	if len(names) > 0 {
		label = strings.Join(names, ", ")
	}
	if res.Services != nil {
		if len(*res.Services) == 0 {
			fmt.Println(dim(fmt.Sprintf("nothing running in %s: nothing to restart", label)))
			return 0
		}
		label = strings.Join(*res.Services, ", ")
	}
	if res.OK {
		fmt.Println(green(fmt.Sprintf("%s: %s", action, label)))
		return 0
	}
	fmt.Println(red(fmt.Sprintf("%s: %s did not become ready (see `orbit logs`)", action, label)))
	return 1
}

// runCtlService is `orbit ctl watch <svc…>` (pause / resume the file watching, `W` in the TUI) and `orbit ctl clear
// [svc…]` (clear the logs, all of them with no names, `c`): they only make sense in an orbit that runs.
func runCtlService(cfg *config.OrbitConfig, action string, names []string) int {
	if action == "watch" && len(names) == 0 {
		errorln("watch needs at least one service or group")
		return 1
	}
	client := connectIPC(cfg)
	if client == nil {
		errorln(notRunning)
		return 1
	}
	defer client.Close()
	hello, err := client.Hello(2 * time.Second)
	if err != nil {
		errorln(err.Error())
		return 1
	}
	known := hello.Config
	if n, bad := unknownTargets(known, names); bad {
		errorln(fmt.Sprintf("unknown service or group %q", n))
		return 1
	}
	if action == "clear" && len(names) == 0 {
		if err := client.Call(ipc.MethodClearLogs, nil, nil); err != nil {
			errorln(err.Error())
			return 1
		}
		fmt.Println(green("logs cleared: all services"))
		return 0
	}
	code := 0
	for _, name := range expand(known, names) {
		if action == "clear" {
			if err := client.Call(ipc.MethodClearLogs, map[string]any{"service": name}, nil); err != nil {
				errorln(fmt.Sprintf("%s: %v", name, err))
				code = 1
				continue
			}
			fmt.Println(green("logs cleared: " + name))
			continue
		}
		var res struct {
			Watch *string `json:"watch"`
		}
		if err := client.Call(ipc.MethodToggleWatch, map[string]any{"service": name}, &res); err != nil {
			errorln(fmt.Sprintf("%s: %v", name, err))
			code = 1
			continue
		}
		switch {
		case res.Watch == nil:
			fmt.Println(yellow(name + " has no watch in orbit.yaml"))
			code = 1
		case *res.Watch == "paused":
			fmt.Println(yellow("watch paused: " + name))
		default:
			fmt.Println(green("watch resumed: " + name))
		}
	}
	return code
}

// upRunning is `orbit up` while orbit already runs the project: like `docker compose up` on a running stack, it
// applies what changed in orbit.yaml (asking first on a terminal) and starts what was asked for.
func upRunning(cfg *config.OrbitConfig, names []string, detached bool) int {
	client := connectIPC(cfg)
	if client == nil {
		errorln(notRunning)
		return 1
	}
	defer client.Close()
	hello, err := client.Hello(2 * time.Second)
	if err != nil {
		errorln(err.Error())
		return 1
	}
	diff := config.DiffConfig(hello.Config, cfg)
	if !diff.IsEmpty() {
		fmt.Println(bold("orbit.yaml differs from the running orbit:"))
		printDiff(diff)
		// no terminal to ask on (a script, CI): apply, as compose does
		answer := "y"
		if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			fmt.Print("apply? [Y/n] ")
			var in string
			fmt.Scanln(&in)
			answer = strings.ToLower(strings.TrimSpace(in))
		}
		if answer == "" || answer == "y" || answer == "yes" {
			profiles := cfg.Profiles
			if profiles == nil {
				profiles = []string{}
			}
			if err := client.Call(ipc.MethodReload, map[string]any{"profiles": profiles}, nil); err != nil {
				errorln(err.Error())
				return 1
			}
			fmt.Println(green("applied"))
		}
	}
	var res struct {
		OK bool `json:"ok"`
	}
	label := "all services"
	if len(names) > 0 {
		label = strings.Join(names, ", ")
		err = client.Call(ipc.MethodStart, map[string]any{"services": names}, &res)
	} else {
		err = client.Call(ipc.MethodStartAll, nil, &res)
	}
	if err != nil {
		errorln(err.Error())
		return 1
	}
	if res.OK {
		fmt.Println(green("up: " + label))
	} else {
		fmt.Println(red("some services did not become ready (see `orbit logs`)"))
	}
	switch {
	case detached && !hello.Daemon:
		fmt.Println(yellow(fmt.Sprintf("orbit is open in another terminal (pid %d, not a daemon): the services stop when it quits", hello.Pid)))
	case detached:
		fmt.Println(dim("orbit runs in the background: `orbit status` shows the services, `orbit logs` their output, `orbit down` stops them"))
	default:
		fmt.Println(dim("orbit is already running for this project: `orbit logs -f` follows the services, `orbit down` stops them"))
	}
	if res.OK {
		return 0
	}
	return 1
}

// followLive follows the logs of a running orbit over its socket.
// liveHistory is the last lines of each target in a running orbit, sorted by sequence.
func liveHistory(client *ipc.Client, targets []string, lines int) ([]logs.Line, error) {
	var history []logs.Line
	for _, t := range targets {
		var part []logs.Line
		if err := client.Call(ipc.MethodLogs, map[string]any{"service": t, "limit": lines}, &part); err != nil {
			return nil, err
		}
		history = append(history, part...)
	}
	slices.SortStableFunc(history, func(a, b logs.Line) int { return a.Seq - b.Seq })
	return history, nil
}

func followLive(client *ipc.Client, targets []string, opts LogsOptions, show func(logs.Line)) int {
	if opts.Since != "" {
		fmt.Fprintln(os.Stderr, yellow("--since is ignored when following a running orbit"))
	}
	var mu chan struct{} = make(chan struct{}, 1)
	mu <- struct{}{}
	last := 0
	var buffered []logs.Line
	replaying := true
	client.OnNotification(func(m ipc.Message) {
		if m.Method != ipc.NotifyLog {
			return
		}
		var l logs.Line
		if json.Unmarshal(m.Params, &l) != nil {
			return
		}
		<-mu
		defer func() { mu <- struct{}{} }()
		if replaying {
			buffered = append(buffered, l)
		} else if l.Seq > last {
			last = l.Seq
			show(l)
		}
	})
	if err := client.Call(ipc.MethodSubscribe, map[string]any{"states": false, "logs": true, "services": targets}, nil); err != nil {
		errorln(err.Error())
		return 1
	}
	history, err := liveHistory(client, targets, opts.Lines)
	if err != nil {
		errorln(err.Error())
		return 1
	}
	<-mu
	for _, l := range history {
		last = max(last, l.Seq)
		show(l)
	}
	replaying = false
	for _, l := range buffered {
		if l.Seq > last {
			last = l.Seq
			show(l)
		}
	}
	buffered = nil
	mu <- struct{}{}

	stop := make(chan struct{})
	go func() { waitSignal(); close(stop) }()
	select {
	case <-client.Done():
		fmt.Fprintln(os.Stderr, dim("orbit closed"))
	case <-stop:
		client.Close()
	}
	return 0
}
