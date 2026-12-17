package supervisor

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/health"
	"github.com/JGoterris/orbit/internal/core/hooks"
	"github.com/JGoterris/orbit/internal/core/logs"
	"github.com/JGoterris/orbit/internal/core/runner"
	"github.com/JGoterris/orbit/internal/core/watch"
	"github.com/JGoterris/orbit/internal/graph"
	"github.com/JGoterris/orbit/internal/platform"
	"github.com/JGoterris/orbit/internal/proc"
	"github.com/JGoterris/orbit/internal/state"
)

func (s *Supervisor) Start(name string) bool {
	svc := s.Service(name)
	if svc == nil {
		return false
	}
	if svc.Type == config.TypeExternal {
		return s.checkExternal(name)
	}

	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return false
	}
	st, rt := s.states[name], s.rt[name]
	if st == nil || rt == nil {
		s.mu.Unlock()
		return false
	}
	if s.isReadyLocked(name, st.Status) {
		s.mu.Unlock()
		return true
	}
	switch st.Status {
	case Waiting, Starting:
		s.mu.Unlock()
		return <-s.waitReadyChan(name)
	case Unhealthy:
		s.mu.Unlock()
		return false
	}
	var stopDone chan struct{}
	if st.Status == Stopping {
		stopDone = rt.stopDone
	}
	s.mu.Unlock()
	if stopDone != nil {
		<-stopDone
	}

	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return false
	}
	st, rt = s.states[name], s.rt[name]
	if st == nil || rt == nil {
		s.mu.Unlock()
		return false
	}
	// claim the run (new gen + Waiting) atomically, so a concurrent Start waits for it instead of failing
	if s.isReadyLocked(name, st.Status) {
		s.mu.Unlock()
		return true
	}
	switch st.Status {
	case Waiting, Starting:
		s.mu.Unlock()
		return <-s.waitReadyChan(name)
	case Unhealthy:
		s.mu.Unlock()
		return false
	}
	if rt.restartTimer != nil {
		rt.restartTimer.Stop()
		rt.restartTimer = nil
	}
	rt.gen++
	gen := rt.gen
	postStop := rt.postStop
	claimed := s.apply(name, func(st *ServiceState) { st.Status, st.WaitingOn, st.Error = Waiting, nil, "" })
	s.mu.Unlock()
	claimed()
	// the previous run's post_stop must be over before this one begins
	if postStop != nil {
		<-postStop
	}
	if !s.isGen(name, gen) {
		return false
	}

	if len(svc.DependsOn) > 0 {
		deps := svc.DependsOn
		s.update(name, func(st *ServiceState) { st.Status, st.WaitingOn, st.Error = Waiting, deps, "" })
		results := make([]bool, len(deps))
		var wg sync.WaitGroup
		for i, d := range deps {
			wg.Add(1)
			go func() { defer wg.Done(); results[i] = s.Start(d) }()
		}
		wg.Wait()
		if !s.isGen(name, gen) {
			return false
		}
		var failed []string
		for i, d := range deps {
			if !results[i] {
				failed = append(failed, d)
			}
		}
		if len(failed) > 0 {
			s.fail(name, "dependency not ready: "+strings.Join(failed, ", "), true)
			return false
		}
	}

	// the config is read again now that the dependencies are up: one of them may have moved to another port (movePort)
	// while this service waited, and a reload leaves waiting services alone
	s.mu.Lock()
	svc = s.cfg.Services[name]
	if svc == nil || rt.gen != gen {
		s.mu.Unlock()
		return false
	}
	rt.healthFailures = 0
	starting := s.apply(name, func(st *ServiceState) { st.Status, st.WaitingOn, st.Error, st.ExitCode = Starting, nil, "", nil })
	s.mu.Unlock()
	starting()

	// every port of the service must be free; an automatic one that someone else took moves to another
	for i := 0; svc.Type != config.TypeCompose && i < len(svc.AllPorts()); i++ {
		p := svc.AllPorts()[i]
		if !portInUse(p.Port, p.Auto) {
			continue
		}
		if !s.isGen(name, gen) {
			return false
		}
		busy, who := p.Port, platform.WhoListens(p.Port)
		if p.Auto {
			if moved := s.movePort(name, p.Name, gen, busy, who); moved != nil && i < len(moved.AllPorts()) {
				svc = moved
			}
		}
		p = svc.AllPorts()[i]
		if p.Port == busy || proc.IsPortOpen(p.Port, "", 0) {
			if !s.isGen(name, gen) {
				return false
			}
			msg := fmt.Sprintf("port %d is already in use", p.Port)
			if p.Name != "" {
				msg = fmt.Sprintf("port %d (%s) is already in use", p.Port, p.Name)
			}
			if who := platform.WhoListens(p.Port); who != "" {
				msg += " by " + who
			}
			if !p.Auto && s.Config().Worktree != nil {
				msg += " — another worktree of the project may be using it: `port: auto`, passed on with ${self.port}, gives each copy its own"
			}
			s.fail(name, msg, true)
			return false
		}
	}

	// env files are re-read on every start, so editing a .env only needs a restart
	fromFiles, err := config.ReadEnvFiles(svc.EnvFiles)
	if err != nil {
		s.fail(name, err.Error(), true)
		return false
	}
	env := map[string]string{}
	for k, v := range fromFiles {
		env[k] = v
	}
	for k, v := range svc.Env {
		env[k] = v
	}
	if len(svc.EnvFiles) > 0 {
		root := s.Config().Root
		files := make([]string, len(svc.EnvFiles))
		for i, f := range svc.EnvFiles {
			files[i] = f.Path
			if r, err := filepath.Rel(root, f.Path); err == nil && r != "" {
				files[i] = r
			}
		}
		s.Log(name, fmt.Sprintf("env: %d vars from %s", len(fromFiles), strings.Join(files, ", ")))
	}
	s.mu.Lock()
	rt.env = env
	s.mu.Unlock()

	if svc.Hooks != nil && len(svc.Hooks.PreStart) > 0 {
		res := s.runHook(name, hooks.PreStart, svc.Hooks.PreStart, nil)
		if !s.isGen(name, gen) {
			return false
		}
		if !res.OK {
			s.fail(name, res.Error, false) // the hook runner already logged it
			return false
		}
	}

	r := s.makeRunner(name, svc, env)
	s.mu.Lock()
	if rt.gen != gen || s.disposed {
		s.mu.Unlock()
		return false
	}
	rt.runner = r
	rt.logReady = svc.ReadyWhen == nil
	rt.adopted = false
	rt.userStopping = false
	s.mu.Unlock()
	if svc.Type == config.TypeProcess {
		s.Log(name, "$ "+svc.Cmd)
	} else {
		s.Log(name, fmt.Sprintf("starting %s service", svc.Type))
	}
	if err := r.Start(); err != nil {
		s.mu.Lock()
		if rt.runner == r {
			rt.runner = nil
		}
		current := rt.gen == gen && !s.disposed
		s.mu.Unlock()
		if current {
			s.fail(name, err.Error(), true)
		}
		return false
	}
	s.mu.Lock()
	superseded := rt.gen != gen || s.disposed
	if superseded && rt.runner == r {
		rt.runner = nil
	}
	s.mu.Unlock()
	if superseded {
		// Stop / Dispose / Reload ran while r.Start() was in flight: clean up immediately so nothing is orphaned.
		_ = r.Stop(svc.StopTimeout)
		r.Release()
		return false
	}

	s.mu.Lock()
	logReady := rt.logReady
	s.mu.Unlock()
	status := Running
	// a oneshot task is "starting" until it exits; its exit code is its health check
	if svc.Health != nil || svc.Oneshot || !logReady {
		status = Starting
	}
	pid, cid := r.Pid(), r.ContainerID()
	if !s.updateIfGen(name, gen, func(st *ServiceState) {
		st.Status, st.Pid, st.ContainerID, st.Health = status, pid, cid, ""
		st.StartedAt, st.StoppedAt, st.Adopted = time.Now().UnixMilli(), 0, false
	}) {
		return false
	}
	s.persist()
	if !svc.Oneshot {
		s.scheduleHealth(name, gen, 300*time.Millisecond)
	}

	timeout := time.Duration(svc.StartTimeout) * time.Millisecond
	select {
	case ready := <-s.waitReadyChan(name):
		if ready && s.isGen(name, gen) && svc.Hooks != nil && len(svc.Hooks.PostStart) > 0 {
			go s.runPostStart(name, gen)
		}
		return ready
	case <-time.After(timeout):
		if !s.isGen(name, gen) || s.IsReady(name) {
			return s.IsReady(name)
		}
		msg := fmt.Sprintf("not ready after %ds", (svc.StartTimeout+500)/1000)
		if !s.updateIfGen(name, gen, func(st *ServiceState) { st.Status, st.Error = Unhealthy, msg }) {
			return false
		}
		s.Log(name, fmt.Sprintf("not ready after %ds (%s)", (svc.StartTimeout+500)/1000, health.DescribeReadiness(svc)))
		s.flushWaiters(name, false)
		return false
	}
}

// portInUse is whether something listens on port. For a `port: auto` one, which orbit would move, it gives the
// previous run of the service a moment to let go of it first: a restart must not change the port for nothing.
func portInUse(port int, auto bool) bool {
	open := proc.IsPortOpen(port, "", 0)
	for i := 0; open && auto && i < 8; i++ {
		time.Sleep(250 * time.Millisecond)
		open = proc.IsPortOpen(port, "", 0)
	}
	return open
}

// movePort gives the `port: auto` port of service name (portName, "" for its only port), which someone else took
// (busy), a new port, and applies it to the project like an edit of orbit.yaml: the running services that refer to it
// restart with the new value. It returns the new config of the service, nil when it could not move it.
func (s *Supervisor) movePort(name, portName string, gen, busy int, who string) *config.ServiceConfig {
	// moving the port reloads orbit.yaml, which would apply edits nobody confirmed yet
	if s.Pending() != nil {
		s.Log(name, fmt.Sprintf("⚠ port %d is in use, but orbit.yaml has changes waiting to be applied (U): apply or undo them, then start it again to get another port", busy))
		return nil
	}
	prev := s.Config()
	// the fixed ports of the project; AutoPorts already keeps the automatic ones apart
	avoid := map[int]bool{busy: true}
	for _, other := range prev.Services {
		for _, p := range other.AllPorts() {
			if !p.Auto {
				avoid[p.Port] = true
			}
		}
	}
	port, err := state.ReassignPort(prev.Root, prev.Name, config.PortKey(name, portName), avoid)
	if err != nil {
		s.Log(name, "⚠ could not pick another port: "+err.Error())
		return nil
	}
	by := ""
	if who != "" {
		by = " by " + who
	}
	what := fmt.Sprintf("port %d", busy)
	if portName != "" {
		what += " (" + portName + ")"
	}
	s.Log(name, fmt.Sprintf("⚠ %s is in use%s — `port: auto` moves it to %d", what, by, port))

	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	next, err := config.LoadConfig(config.LoadOptions{File: prev.File, Dir: prev.Root, AllowEmpty: true, Profiles: prev.Profiles, ProfilesSet: true})
	if err != nil {
		s.Log(name, "⚠ could not reload orbit.yaml with the new port: "+err.Error())
		return nil
	}
	// this service and the ones still waiting have launched nothing yet: they read the new config when they do
	skip := map[string]bool{name: true}
	s.mu.Lock()
	for n, st := range s.states {
		if st.Status == Waiting {
			skip[n] = true
		}
	}
	s.mu.Unlock()
	if _, err := s.applyConfig(next, skip); err != nil {
		s.Log(name, "⚠ could not apply the new port: "+err.Error())
		return nil
	}
	svc := s.Service(name)
	if svc == nil || !s.isGen(name, gen) {
		return nil
	}
	return svc
}

// Stop stops a service, stopping everything that depends on it first.
func (s *Supervisor) Stop(name string, opts StopOptions) {
	svc := s.Service(name)
	// orbit does not run an external service, so there is nothing to stop (and its dependents keep running)
	if svc == nil || svc.Type == config.TypeExternal {
		return
	}
	if !opts.NoDependents {
		var wg sync.WaitGroup
		for _, d := range s.Dependents()[name] {
			if s.IsUp(d) {
				wg.Add(1)
				go func() { defer wg.Done(); s.Stop(d, StopOptions{KeepAdopted: opts.KeepAdopted}) }()
			}
		}
		wg.Wait()
	}

	s.mu.Lock()
	rt, st := s.rt[name], s.states[name]
	if rt == nil {
		s.mu.Unlock()
		return
	}
	if opts.KeepAdopted && rt.adopted && rt.runner != nil {
		// only stop following it
		rt.gen++
		if rt.healthTimer != nil {
			rt.healthTimer.Stop()
		}
		r := rt.runner
		rt.runner = nil
		s.mu.Unlock()
		r.Release()
		s.flushWaiters(name, false)
		return
	}
	if rt.stopDone != nil {
		done := rt.stopDone
		s.mu.Unlock()
		<-done
		return
	}
	if rt.restartTimer != nil {
		rt.restartTimer.Stop()
		rt.restartTimer = nil
	}
	rt.gen++
	hookPid, postStartPid := rt.hookPid, rt.postStartPid
	r := rt.runner
	if r == nil || isTerminal(st.Status) {
		rt.runner = nil
		wasStopped := st.Status == Stopped
		var post func()
		if !wasStopped {
			post = s.apply(name, func(st *ServiceState) { st.Status, st.WaitingOn = Stopped, nil })
		}
		s.mu.Unlock()
		if hookPid != 0 {
			platform.KillTree(hookPid, syscall.SIGKILL)
		}
		if postStartPid != 0 && postStartPid != hookPid {
			platform.KillTree(postStartPid, syscall.SIGKILL)
		}
		if post != nil {
			post()
		}
		s.flushWaiters(name, false)
		return
	}
	rt.userStopping = true
	done := make(chan struct{})
	rt.stopDone = done
	post := s.apply(name, func(st *ServiceState) { st.Status = Stopping })
	s.mu.Unlock()
	// a pre_start / post_start still running is cut short
	if hookPid != 0 {
		platform.KillTree(hookPid, syscall.SIGKILL)
	}
	if postStartPid != 0 && postStartPid != hookPid {
		platform.KillTree(postStartPid, syscall.SIGKILL)
	}
	post()
	s.Log(name, "stopping…")

	defer func() {
		s.mu.Lock()
		rt.stopDone = nil
		s.mu.Unlock()
		close(done)
	}()
	if err := r.Stop(svc.StopTimeout); err != nil {
		s.Log(name, "stop failed: "+err.Error())
	}
	s.mu.Lock()
	if rt.healthTimer != nil {
		rt.healthTimer.Stop()
	}
	if rt.runner == r {
		rt.runner = nil
	}
	cur := s.cfg.Services[name]
	s.mu.Unlock()
	if cur != nil && cur.Hooks != nil && len(cur.Hooks.PostStop) > 0 {
		s.runHook(name, hooks.PostStop, cur.Hooks.PostStop, nil)
	}
	s.update(name, func(st *ServiceState) {
		st.Status, st.Pid, st.StoppedAt, st.Resources, st.Health = Stopped, 0, time.Now().UnixMilli(), nil, ""
	})
	s.persist()
	s.Log(name, "stopped")
	s.flushWaiters(name, false)
}

func (s *Supervisor) Restart(name string) bool {
	s.Stop(name, StopOptions{NoDependents: true})
	return s.Start(name)
}

// Toggle stops a service if it is up and starts it otherwise.
func (s *Supervisor) Toggle(name string) {
	if s.IsUp(name) {
		s.Stop(name, StopOptions{})
	} else {
		s.Start(name)
	}
}

// StartMany starts the given services (dependencies first, in parallel where they allow it).
func (s *Supervisor) StartMany(names []string) {
	var wg sync.WaitGroup
	for _, n := range graph.TopoOrder(s.Deps(), names) {
		if !slices.Contains(names, n) {
			continue
		}
		wg.Add(1)
		go func() { defer wg.Done(); s.Start(n) }()
	}
	wg.Wait()
}

// StartAll starts every service that has `autostart`.
func (s *Supervisor) StartAll() {
	var names []string
	for _, n := range s.Names() {
		if svc := s.Service(n); svc != nil && svc.Autostart {
			names = append(names, n)
		}
	}
	s.StartMany(names)
}

func (s *Supervisor) StopAll() {
	var wg sync.WaitGroup
	for _, n := range s.Names() {
		wg.Add(1)
		go func() { defer wg.Done(); s.Stop(n, StopOptions{}) }()
	}
	wg.Wait()
}

func (s *Supervisor) ToggleWatch(name string) string {
	s.mu.Lock()
	rt := s.rt[name]
	var w *watch.FileWatcher
	if rt != nil {
		w = rt.watcher
	}
	s.mu.Unlock()
	if w == nil {
		return ""
	}
	paused := !w.Paused()
	w.SetPaused(paused)
	status, msg := "active", "watch resumed"
	if paused {
		status, msg = "paused", "watch paused"
	}
	s.Log(name, msg)
	s.update(name, func(st *ServiceState) { st.Watch = status })
	return status
}

// ---------------------------------------------------------------- internals

func (s *Supervisor) startWatchers() {
	for _, name := range s.Names() {
		s.mu.Lock()
		svc, rt := s.cfg.Services[name], s.rt[name]
		if svc == nil || svc.Watch == nil || rt == nil || rt.watcher != nil || s.disposed {
			s.mu.Unlock()
			continue
		}
		w := watch.New(svc.Cwd, *svc.Watch, watch.Hooks{
			OnTrigger: func(files []string) { s.onWatchTrigger(name, files) },
			OnError:   func(msg string) { s.Log(name, msg) },
			OnPending: func(pending bool) {
				s.mu.Lock()
				cur := s.rt[name]
				paused := cur != nil && cur.watcher != nil && cur.watcher.Paused()
				s.mu.Unlock()
				if paused {
					return
				}
				status := "active"
				if pending {
					status = "pending"
				}
				s.update(name, func(st *ServiceState) { st.Watch = status })
			},
		})
		rt.watcher = w
		s.mu.Unlock()
		w.Start()
		s.update(name, func(st *ServiceState) { st.Watch = "active" })
	}
}

func (s *Supervisor) closeWatchers() {
	s.mu.Lock()
	var ws []*watch.FileWatcher
	for _, rt := range s.rt {
		if rt.watcher != nil {
			ws = append(ws, rt.watcher)
			rt.watcher = nil
		}
	}
	s.mu.Unlock()
	for _, w := range ws {
		w.Close()
	}
}

func (s *Supervisor) onWatchTrigger(name string, files []string) {
	st := s.State(name)
	s.mu.Lock()
	disposed := s.disposed
	s.mu.Unlock()
	// a change never starts a service the user stopped, nor interrupts one still waiting for its dependencies
	if st.Status == Stopped || st.Status == Stopping || st.Status == Waiting || disposed {
		return
	}
	shown := strings.Join(files[:min(2, len(files))], ", ")
	if len(files) > 2 {
		shown += fmt.Sprintf(" (+%d more)", len(files)-2)
	}
	s.Log(name, fmt.Sprintf("↻ %s changed — restarting", shown))
	s.mu.Lock()
	if rt := s.rt[name]; rt != nil {
		rt.backoff = time.Second
	}
	s.mu.Unlock()
	go s.Restart(name)
}

func (s *Supervisor) runHook(name string, phase hooks.Phase, list []config.Hook, exitCode *int) hooks.Result {
	s.mu.Lock()
	svc := s.cfg.Services[name]
	rt := s.rt[name]
	if svc == nil || rt == nil {
		s.mu.Unlock()
		return hooks.Result{OK: true}
	}
	env := rt.env
	s.mu.Unlock()
	return hooks.Run(phase, list, hooks.Context{
		Service: name, Cwd: svc.Cwd, Shell: svc.Shell, Env: env, ExitCode: exitCode,
		Log: func(stream logs.Stream, text string) { s.Logs.Append(name, stream, text) },
		Track: func(pid int) {
			s.mu.Lock()
			if phase == hooks.PostStart {
				rt.postStartPid = pid
			} else {
				rt.hookPid = pid
			}
			s.mu.Unlock()
		},
	})
}

// runPostStart never blocks readiness: a failure is reported but the service stays up.
func (s *Supervisor) runPostStart(name string, gen int) {
	svc := s.Service(name)
	if svc == nil || svc.Hooks == nil || len(svc.Hooks.PostStart) == 0 {
		return
	}
	res := s.runHook(name, hooks.PostStart, svc.Hooks.PostStart, nil)
	if !res.OK {
		s.updateIfGen(name, gen, func(st *ServiceState) { st.Error = res.Error })
	}
}

func (s *Supervisor) makeRunner(name string, svc *config.ServiceConfig, env map[string]string) runner.Runner {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newRunnerLocked(name, svc, env)
}

// newRunnerLocked builds the runner from the service config the caller already holds: a reload may remove
// the service from s.cfg while a start is in flight, and that start must not dereference a missing entry.
func (s *Supervisor) newRunnerLocked(name string, svc *config.ServiceConfig, env map[string]string) runner.Runner {
	if env != nil {
		c := *svc
		c.Env = env
		svc = &c
	}
	var r runner.Runner
	cb := runner.Callbacks{
		Log: func(stream logs.Stream, text string) {
			s.Logs.Append(name, stream, text)
			if stream == logs.System {
				return
			}
			s.mu.Lock()
			rt := s.rt[name]
			match := rt != nil && !rt.logReady && rt.runner == r && rt.readyMatch != nil
			var fn func(string) bool
			if match {
				fn = rt.readyMatch
			}
			s.mu.Unlock()
			if fn != nil && fn(logs.CleanLine(text)) {
				s.onLogReady(name)
			}
		},
		Exit: func(code *int, signal string) { s.onExit(name, r, code, signal) },
	}
	if config.IsCoreType(svc.Type) {
		r = runner.New(svc, runner.ProjectOf(s.cfg), cb, state.Files(s.stateDir, name))
	} else {
		r = s.plugins.NewRunner(svc, cb)
	}
	return r
}

func (s *Supervisor) onExit(name string, r runner.Runner, code *int, signal string) {
	s.mu.Lock()
	rt := s.rt[name]
	if rt == nil || rt.runner != r || rt.userStopping {
		s.mu.Unlock()
		return
	}
	rt.runner = nil
	rt.gen++
	gen := rt.gen
	if rt.healthTimer != nil {
		rt.healthTimer.Stop()
	}
	postStartPid := rt.postStartPid
	svc := s.cfg.Services[name]
	var postStopDone chan struct{}
	var postStopHooks []config.Hook
	if svc != nil && svc.Hooks != nil && len(svc.Hooks.PostStop) > 0 {
		postStopDone = make(chan struct{})
		rt.postStop = postStopDone
		postStopHooks = slices.Clone(svc.Hooks.PostStop)
	}
	s.mu.Unlock()
	if postStartPid != 0 {
		platform.KillTree(postStartPid, syscall.SIGKILL)
	}
	s.persist()

	st := s.State(name)
	if svc == nil {
		if postStopDone != nil {
			close(postStopDone)
		}
		return
	}
	ok := code != nil && *code == 0
	var uptime time.Duration
	if st.StartedAt != 0 {
		uptime = time.Since(time.UnixMilli(st.StartedAt))
	}
	how := "code null"
	switch {
	case signal != "":
		how = "signal " + signal
	case code != nil:
		how = fmt.Sprintf("code %d", *code)
	}
	switch {
	case svc.Oneshot && ok:
		s.Log(name, fmt.Sprintf("✓ done in %.1fs", uptime.Seconds()))
	case uptime > 0:
		s.Log(name, fmt.Sprintf("exited with %s after %ds", how, int(uptime.Seconds()+0.5)))
	default:
		s.Log(name, "exited with "+how)
	}
	status := Crashed
	errMsg := "exited with " + strings.TrimPrefix(how, "signal ")
	if ok {
		status, errMsg = Exited, ""
	}
	// a Stop (or Dispose) that came in meanwhile already settled the status: it must not turn back into crashed
	if !s.updateIfGen(name, gen, func(st *ServiceState) {
		st.Status, st.ExitCode, st.Pid, st.StoppedAt, st.Resources, st.Error, st.Health = status, code, 0, time.Now().UnixMilli(), nil, errMsg, ""
	}) {
		if postStopDone != nil {
			s.mu.Lock()
			if rt.postStop == postStopDone {
				rt.postStop = nil
			}
			s.mu.Unlock()
			close(postStopDone)
		}
		return
	}
	s.flushWaiters(name, false)

	// post_stop also runs when the service went down on its own; a restart waits for it (see Start)
	if postStopDone != nil {
		go func() {
			s.runHook(name, hooks.PostStop, postStopHooks, code)
			s.mu.Lock()
			if rt.postStop == postStopDone {
				rt.postStop = nil
			}
			s.mu.Unlock()
			close(postStopDone)
		}()
	}

	// a oneshot that succeeded is finished, whatever the restart policy says
	restart := (svc.Restart == config.RestartAlways && !(svc.Oneshot && ok)) || (svc.Restart == config.RestartOnFailure && !ok)
	if restart {
		// the timer is set under the lock, so a Stop either finds it or has already bumped the generation
		s.mu.Lock()
		if rt.gen != gen || s.disposed {
			s.mu.Unlock()
			return
		}
		if uptime > 30*time.Second {
			rt.backoff = time.Second
		}
		delay := rt.backoff
		rt.backoff = min(rt.backoff*2, 30*time.Second)
		var timer *time.Timer
		timer = time.AfterFunc(delay, func() {
			// a Stop that came while this was already firing cleared it: the service stays stopped
			s.mu.Lock()
			current := rt.restartTimer == timer && !s.disposed
			if current {
				rt.restartTimer = nil
			}
			s.mu.Unlock()
			if current {
				s.update(name, func(st *ServiceState) { st.Restarts++ })
				s.Start(name)
			}
		})
		rt.restartTimer = timer
		s.mu.Unlock()
		s.Log(name, fmt.Sprintf("restarting in %gs (restart: %s)", delay.Seconds(), svc.Restart))
	}
}
