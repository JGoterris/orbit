package runner

import (
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/logs"
	"github.com/JGoterris/orbit/internal/platform"
	"github.com/JGoterris/orbit/internal/proc"
	"github.com/JGoterris/orbit/internal/state"
)

// containerRunner is the shared plumbing of docker and compose services: follow logs and wait for the exit code of
// a container id.
type containerRunner struct {
	svc *config.ServiceConfig
	cb  Callbacks

	mu          sync.Mutex
	containerID string
	followers   []*exec.Cmd
	generation  int
}

func (c *containerRunner) Pid() int         { return 0 }
func (c *containerRunner) StartTime() int64 { return 0 }

func (c *containerRunner) ContainerID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.containerID
}

// runStreaming runs a launcher command (e.g. an image pull) streaming its stderr into the logs; it returns its
// exit code and stdout.
func (c *containerRunner) runStreaming(argv []string, dir string, env map[string]string) (int, string, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = proc.EnvList(env)
	}
	stdout, err1 := cmd.StdoutPipe()
	stderr, err2 := cmd.StderrPipe()
	if err1 != nil {
		return 127, "", err1
	}
	if err2 != nil {
		return 127, "", err2
	}
	if err := cmd.Start(); err != nil {
		return 127, "", err
	}
	var out strings.Builder
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); logs.PipeLines(stdout, func(l string) { out.WriteString(l + "\n") }) }()
	go func() { defer wg.Done(); logs.PipeLines(stderr, func(l string) { c.cb.Log(logs.System, l) }) }()
	wg.Wait()
	err := cmd.Wait()
	code := 0
	if err != nil {
		code = 1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
	}
	return code, out.String(), nil
}

// follow streams the container's logs and watches for it to exit.
func (c *containerRunner) follow(id string, tail int) { c.followRetry(id, tail, 0) }

func (c *containerRunner) followRetry(id string, tail int, attempt int) {
	c.detach()
	c.mu.Lock()
	c.generation++
	gen := c.generation
	c.containerID = id
	c.mu.Unlock()

	// detached: a ctrl+c in the terminal must not kill our watchers before we stop the container
	logsCmd := exec.Command("docker", "logs", "-f", "--tail", strconv.Itoa(tail), id)
	platform.SetDetached(logsCmd)
	stdout, err := logsCmd.StdoutPipe()
	if err != nil {
		c.cb.Log(logs.System, "cannot follow the container: "+err.Error())
		return
	}
	stderr, err := logsCmd.StderrPipe()
	if err != nil {
		c.cb.Log(logs.System, "cannot follow the container: "+err.Error())
		return
	}
	waitCmd := exec.Command("docker", "wait", id)
	platform.SetDetached(waitCmd)
	waitOut, err := waitCmd.StdoutPipe()
	if err != nil {
		c.cb.Log(logs.System, "cannot follow the container: "+err.Error())
		return
	}
	if err := logsCmd.Start(); err != nil {
		c.cb.Log(logs.System, "cannot follow the container: "+err.Error())
		return
	}
	if err := waitCmd.Start(); err != nil {
		if logsCmd.Process != nil {
			_ = logsCmd.Process.Kill()
		}
		_ = logsCmd.Wait()
		c.cb.Log(logs.System, "cannot follow the container: "+err.Error())
		return
	}
	c.mu.Lock()
	if gen != c.generation {
		c.mu.Unlock()
		if logsCmd.Process != nil {
			_ = logsCmd.Process.Kill()
		}
		if waitCmd.Process != nil {
			_ = waitCmd.Process.Kill()
		}
		_ = logsCmd.Wait()
		_ = waitCmd.Wait()
		return
	}
	c.followers = []*exec.Cmd{logsCmd, waitCmd}
	c.mu.Unlock()

	var logWg sync.WaitGroup
	logWg.Add(2)
	go func() { defer logWg.Done(); logs.PipeLines(stdout, func(l string) { c.cb.Log(logs.Stdout, l) }) }()
	go func() { defer logWg.Done(); logs.PipeLines(stderr, func(l string) { c.cb.Log(logs.Stderr, l) }) }()
	go func() {
		data, _ := io.ReadAll(waitOut)
		_ = waitCmd.Wait()
		logWg.Wait()
		_ = logsCmd.Wait()
		c.mu.Lock()
		stale := gen != c.generation
		c.mu.Unlock()
		if stale {
			return // detached on purpose
		}
		code, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			// the watcher died, not necessarily the container
			res := proc.Exec([]string{"docker", "inspect", "-f", "{{.State.Running}} {{.State.ExitCode}}", id}, proc.Options{Timeout: 5 * time.Second})
			running, exitCode, _ := strings.Cut(strings.TrimSpace(res.Stdout), " ")
			c.mu.Lock()
			stale = gen != c.generation
			c.mu.Unlock()
			if stale {
				return
			}
			if running == "true" {
				delay := min(time.Duration(250<<min(attempt, 4))*time.Millisecond, 5*time.Second)
				time.Sleep(delay)
				c.mu.Lock()
				stale = gen != c.generation
				c.mu.Unlock()
				if !stale {
					c.followRetry(id, 0, attempt+1)
				}
				return
			}
			if n, err := strconv.Atoi(exitCode); err == nil {
				c.cb.Exit(&n, "")
			} else {
				c.cb.Exit(nil, "")
			}
			return
		}
		c.cb.Exit(&code, "")
	}()
}

func (c *containerRunner) detach() {
	c.mu.Lock()
	c.generation++
	followers := c.followers
	c.followers = nil
	c.mu.Unlock()
	for _, f := range followers {
		if f.Process != nil {
			f.Process.Kill()
		}
	}
}

func (c *containerRunner) KillSync() { c.detach() }
func (c *containerRunner) Release()  { c.detach() }

// rootLabel says which folder's orbit made a container: two copies of a project with the same name (two clones of
// its repository) would otherwise take each other's containers for their own.
const rootLabel = "orbit.root"

// containerOwner is the orbit.root label of the container called name; exists is false when there is no such
// container. A container from an orbit that did not label it has no owner, and passes for anyone's.
func containerOwner(name string) (root string, exists bool) {
	res := proc.Exec([]string{"docker", "inspect", "-f", `{{index .Config.Labels "` + rootLabel + `"}}`, name}, proc.Options{Timeout: 5 * time.Second})
	if res.Code != 0 {
		return "", false
	}
	root = strings.TrimSpace(res.Stdout)
	if root == "<no value>" {
		root = ""
	}
	return root, true
}

// ForeignContainer is the folder of the other orbit project that owns the container orbit would give service, ""
// when there is no such container or it is this project's.
func ForeignContainer(p Project, service string) string {
	if root, exists := containerOwner(ContainerName(p.Scope, service)); exists && root != "" && root != p.Root {
		return root
	}
	return ""
}

// RemoveContainer removes the container of service, unless it belongs to another copy of the project. It reports
// whether there was one to remove.
func RemoveContainer(p Project, service string) bool {
	name := ContainerName(p.Scope, service)
	if root, exists := containerOwner(name); !exists || root != "" && root != p.Root {
		return false
	}
	return proc.Exec([]string{"docker", "rm", "-f", name}, proc.Options{Timeout: 15 * time.Second}).Code == 0
}

// RemoveLeftoverContainer removes the container of a service no longer in orbit.yaml, if orbit labelled it for
// that service in this project.
func RemoveLeftoverContainer(p Project, service string) bool {
	name := ContainerName(p.Scope, service)
	res := proc.Exec([]string{"docker", "inspect", "-f", `{{index .Config.Labels "orbit.service"}}`, name}, proc.Options{Timeout: 5 * time.Second})
	if res.Code != 0 || strings.TrimSpace(res.Stdout) != service || ForeignContainer(p, service) != "" {
		return false
	}
	return proc.Exec([]string{"docker", "rm", "-f", name}, proc.Options{Timeout: 15 * time.Second}).Code == 0
}

// DockerRunner runs a `docker run` container.
type DockerRunner struct {
	containerRunner
	name    string
	project Project
}

func newDocker(svc *config.ServiceConfig, project Project, cb Callbacks) *DockerRunner {
	return &DockerRunner{containerRunner: containerRunner{svc: svc, cb: cb}, name: ContainerName(project.Scope, svc.Name), project: project}
}

func (r *DockerRunner) Attach(*state.SavedService) (bool, error) {
	if ForeignContainer(r.project, r.svc.Name) != "" {
		return false, nil
	}
	res := proc.Exec([]string{"docker", "inspect", "-f", "{{.State.Running}} {{.Id}}", r.name}, proc.Options{Timeout: 5 * time.Second})
	running, id, _ := strings.Cut(strings.TrimSpace(res.Stdout), " ")
	if res.Code != 0 || running != "true" || id == "" {
		return false, nil
	}
	r.follow(id, 50)
	return true, nil
}

func (r *DockerRunner) Start() error {
	if other := ForeignContainer(r.project, r.svc.Name); other != "" {
		return fmt.Errorf("container %s belongs to the orbit project in %s: give one of the two another `name:` in orbit.yaml", r.name, other)
	}
	proc.Exec([]string{"docker", "rm", "-f", r.name}, proc.Options{Timeout: 15 * time.Second})
	argv := []string{"docker", "run", "-d", "--name", r.name, "--label", "orbit.service=" + r.svc.Name}
	if r.project.Root != "" {
		argv = append(argv, "--label", rootLabel+"="+r.project.Root)
	}
	for _, p := range r.svc.Ports {
		argv = append(argv, "-p", p)
	}
	envKeys := make([]string, 0, len(r.svc.Env))
	for k := range r.svc.Env {
		envKeys = append(envKeys, k)
	}
	slices.Sort(envKeys)
	for _, k := range envKeys {
		// Pass only `-e KEY` so secret values come from cmd.Env rather than argv/logs/procfs.
		argv = append(argv, "-e", k)
	}
	for _, v := range r.svc.Volumes {
		argv = append(argv, "-v", v)
	}
	argv = append(argv, r.svc.DockerArgs...)
	argv = append(argv, r.svc.Image)
	if r.svc.Cmd != "" {
		argv = append(argv, SplitArgs(r.svc.Cmd)...)
	}
	r.cb.Log(logs.System, "$ "+strings.Join(argv, " "))
	code, stdout, err := r.runStreaming(argv, r.svc.Cwd, r.svc.Env)
	if err != nil {
		return fmt.Errorf("docker run failed: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	id := strings.TrimSpace(lines[len(lines)-1])
	if code != 0 || id == "" {
		return fmt.Errorf("docker run failed (exit %d)", code)
	}
	r.follow(id, 200)
	return nil
}

func (r *DockerRunner) Stop(timeoutMs int64) error {
	target := r.ContainerID()
	if target == "" {
		target = r.name
	}
	secs := strconv.FormatInt((timeoutMs+999)/1000, 10)
	proc.Exec([]string{"docker", "stop", "-t", secs, target}, proc.Options{Timeout: time.Duration(timeoutMs+10_000) * time.Millisecond})
	proc.Exec([]string{"docker", "rm", "-f", target}, proc.Options{Timeout: 10 * time.Second})
	return nil
}

// ComposeRunner runs one service of a compose file.
type ComposeRunner struct{ containerRunner }

func newCompose(svc *config.ServiceConfig, cb Callbacks) *ComposeRunner {
	return &ComposeRunner{containerRunner{svc: svc, cb: cb}}
}

func (r *ComposeRunner) base() []string {
	argv := []string{"docker", "compose", "-f", r.svc.ComposeFile}
	if r.svc.ComposeProject != "" {
		argv = append(argv, "-p", r.svc.ComposeProject)
	}
	return argv
}

// currentID is the service's container, also when it already exited.
func (r *ComposeRunner) currentID() string {
	res := proc.Exec(append(r.base(), "ps", "-a", "-q", r.svc.ComposeService), proc.Options{Dir: r.svc.Cwd, Timeout: 10 * time.Second})
	if res.Code != 0 {
		return ""
	}
	first, _, _ := strings.Cut(strings.TrimSpace(res.Stdout), "\n")
	return strings.TrimSpace(first)
}

func (r *ComposeRunner) Attach(*state.SavedService) (bool, error) {
	id := r.currentID()
	if id == "" {
		return false, nil
	}
	res := proc.Exec([]string{"docker", "inspect", "-f", "{{.State.Running}}", id}, proc.Options{Timeout: 5 * time.Second})
	if strings.TrimSpace(res.Stdout) != "true" {
		return false, nil
	}
	r.follow(id, 50)
	return true, nil
}

func (r *ComposeRunner) Start() error {
	argv := append(r.base(), "up", "-d", "--no-deps", r.svc.ComposeService)
	r.cb.Log(logs.System, "$ "+strings.Join(argv, " "))
	code, _, err := r.runStreaming(argv, r.svc.Cwd, r.svc.Env)
	if err != nil {
		return fmt.Errorf("docker compose up failed: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("docker compose up failed (exit %d)", code)
	}
	id := r.currentID()
	if id == "" {
		return fmt.Errorf("container not found after docker compose up")
	}
	r.follow(id, 200)
	return nil
}

func (r *ComposeRunner) Stop(timeoutMs int64) error {
	argv := append(r.base(), "stop", "-t", strconv.FormatInt((timeoutMs+999)/1000, 10), r.svc.ComposeService)
	proc.Exec(argv, proc.Options{Dir: r.svc.Cwd, Timeout: time.Duration(timeoutMs+15_000) * time.Millisecond})
	return nil
}
