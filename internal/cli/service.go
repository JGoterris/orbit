package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/console"
	"github.com/JGoterris/orbit/internal/core/supervisor"
	"github.com/JGoterris/orbit/internal/ipc"
	"github.com/JGoterris/orbit/internal/proc"
)

// The commands on one service that the TUI has as keys: `orbit console` (i), `orbit env` (e), `orbit browse` (o).

// lookupService is the service a command names, with a hint when there is no such service.
func lookupService(cfg *config.OrbitConfig, name, usage string) *config.ServiceConfig {
	if name == "" {
		errorln("usage: " + usage)
		return nil
	}
	if svc := cfg.Services[name]; svc != nil {
		return svc
	}
	msg := fmt.Sprintf("unknown service %q", name)
	if s := config.Suggest(name, cfg.Order); s != "" {
		msg += fmt.Sprintf(" (did you mean %q?)", s)
	} else if len(cfg.Order) > 0 {
		msg += " (services: " + strings.Join(cfg.Order, ", ") + ")"
	}
	errorln(msg)
	return nil
}

// serviceState is the state of a service in the orbit that runs the project, the zero state when nothing runs.
func serviceState(cfg *config.OrbitConfig, name string) supervisor.ServiceState {
	client := connectIPC(cfg)
	if client == nil {
		return supervisor.ServiceState{}
	}
	defer client.Close()
	var services []supervisor.ServiceState
	if client.CallWithin(10*time.Second, ipc.MethodSnapshot, nil, &services) != nil {
		return supervisor.ServiceState{}
	}
	for _, s := range services {
		if s.Name == name {
			return s
		}
	}
	return supervisor.ServiceState{}
}

// RunConsole is `orbit console <service> [-- command…]`: the console of `i` in the TUI, on this terminal. A process
// gets its `console:` command (or the shell) in its cwd and env; a container gets `docker exec` into it, so it must
// be running. With a command after `--`, that runs instead, and its exit code is orbit's.
func RunConsole(cfg *config.OrbitConfig, name string, argv []string) int {
	svc := lookupService(cfg, name, "orbit console <service> [-- command…]")
	if svc == nil {
		return 1
	}
	var st supervisor.ServiceState
	if svc.Type != config.TypeProcess && svc.Type != config.TypeExternal {
		st = serviceState(cfg, name)
	}
	tty := term.IsTerminal(os.Stdin.Fd())
	spec, err := console.Resolve(svc, console.ServiceState{Status: string(st.Status), ContainerID: st.ContainerID},
		console.ResolveOptions{TTY: tty, Argv: argv})
	if err != nil {
		if st.ContainerID == "" && svc.Type != config.TypeProcess && svc.Type != config.TypeExternal {
			err = fmt.Errorf("%w: start it with `orbit ctl start %s`", err, name)
		}
		errorln(err.Error())
		return 1
	}
	if tty && len(argv) == 0 {
		fmt.Fprintln(os.Stderr, dim(fmt.Sprintf("» %s: %s (exit to come back)", name, spec.Title)))
	}
	return runForeground(spec.Argv, spec.Cwd, spec.Env, false, "console of "+name)
}

// envJSON is one variable in `orbit env --json`.
type envJSON struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Source string `json:"source"`
	Secret bool   `json:"secret,omitempty"`
}

const masked = "••••••"

// RunEnv is `orbit env <service> [--reveal] [--json]`: the environment variables orbit gives the service (its
// env_file and env:, as `e` shows them), with the values that look secret masked unless --reveal.
func RunEnv(cfg *config.OrbitConfig, name string, reveal, asJSON bool) int {
	svc := lookupService(cfg, name, "orbit env <service> [--reveal] [--json]")
	if svc == nil {
		return 1
	}
	entries, missing := config.ResolveEnv(svc.Env, svc.EnvFiles, cfg.Root)
	for _, f := range missing {
		fmt.Fprintln(os.Stderr, yellow("missing env file: "+f))
	}
	hidden := 0
	value := func(e config.EnvEntry) string {
		if !reveal && config.IsSecretEnv(e.Key, e.Value) {
			hidden++
			return masked
		}
		return e.Value
	}
	if asJSON {
		out := make([]envJSON, 0, len(entries))
		for _, e := range entries {
			out = append(out, envJSON{Key: e.Key, Value: value(e), Source: e.Source, Secret: config.IsSecretEnv(e.Key, e.Value)})
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	if len(entries) == 0 {
		fmt.Fprintln(os.Stderr, dim(name+" has no environment variables in orbit.yaml"))
		return 0
	}
	// KEY=value, one per line, so the output can be pasted into a .env; the source only on a terminal
	flat := strings.NewReplacer("\r\n", `\n`, "\n", `\n`, "\r", `\r`)
	lines := make([]string, len(entries))
	width := 0
	for i, e := range entries {
		lines[i] = e.Key + "=" + flat.Replace(value(e))
		width = max(width, cellWidth(lines[i]))
	}
	width = min(width, 72)
	for i, e := range entries {
		if useColor {
			fmt.Println(padEnd(lines[i], width) + "  " + dim("# "+e.Source))
		} else {
			fmt.Println(lines[i])
		}
	}
	if hidden > 0 {
		fmt.Fprintln(os.Stderr, dim(fmt.Sprintf("%d %s masked: --reveal shows %s", hidden,
			pluralWord(hidden, "secret", "secrets"), pluralWord(hidden, "it", "them"))))
	}
	return 0
}

// RunBrowse is `orbit browse <service>`: opens the service's url (or http://localhost:<port>) in the browser.
func RunBrowse(cfg *config.OrbitConfig, name string) int {
	svc := lookupService(cfg, name, "orbit browse <service>")
	if svc == nil {
		return 1
	}
	url := svc.URL
	if url == "" && svc.Port != 0 {
		url = fmt.Sprintf("http://localhost:%d", svc.Port)
	}
	if url == "" {
		errorln(name + " has no port or url in orbit.yaml")
		return 1
	}
	if !proc.OpenURL(url) {
		errorln("could not open a browser: " + url)
		return 1
	}
	fmt.Println("opening " + url)
	return 0
}
