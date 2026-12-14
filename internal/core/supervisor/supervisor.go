// Package supervisor runs the services of a project: it starts them in dependency order, health-checks them,
// restarts them, follows their output and resources, and applies changes to orbit.yaml to what is running.
package supervisor

import (
	"fmt"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/logs"
	"github.com/JGoterris/orbit/internal/core/metrics"
	"github.com/JGoterris/orbit/internal/core/notify"
	"github.com/JGoterris/orbit/internal/core/resources"
	"github.com/JGoterris/orbit/internal/core/runner"
	"github.com/JGoterris/orbit/internal/core/watch"
	"github.com/JGoterris/orbit/internal/graph"
	"github.com/JGoterris/orbit/internal/platform"
	"github.com/JGoterris/orbit/internal/plugins"
	"github.com/JGoterris/orbit/internal/state"
	"github.com/JGoterris/orbit/pluginsdk/protocol"
)

type Status string

const (
	Stopped   Status = "stopped"   // never started / stopped by the user
	Waiting   Status = "waiting"   // waiting for dependencies to become ready
	Starting  Status = "starting"  // launched, health check not passing yet
	Running   Status = "running"   // up, no health check configured
	Healthy   Status = "healthy"   // up and health check passing
	Unhealthy Status = "unhealthy" // up but health check failing
	Stopping  Status = "stopping"
	Exited    Status = "exited"  // exited on its own with code 0
	Crashed   Status = "crashed" // exited on its own with code != 0
	Failed    Status = "failed"  // could not be started (dependency failed, port busy, launch error, timeout)
)

// IsUp: the service is running (or about to be).
func IsUp(s Status) bool {
	return s == Starting || s == Running || s == Healthy || s == Unhealthy
}

func isTerminal(s Status) bool { return s == Stopped || s == Exited || s == Crashed || s == Failed }

// IsReadyStatus: ready to be depended on: up (and healthy if checked), or a oneshot task that finished OK.
func IsReadyStatus(s Status, oneshot bool) bool {
	return s == Running || s == Healthy || (s == Exited && oneshot)
}

// History is how many cpu / memory samples a ServiceState keeps.
const History = 60

// PendingConfig is a change in the config file nobody applied yet.
type PendingConfig struct {
	Diff *config.ConfigDiff `json:"diff,omitempty"`
	// Error: the file does not load, so there is nothing to apply until it is fixed
	Error string `json:"error,omitempty"`
}

// ServiceState is what the UI and the socket show about a service.
type ServiceState struct {
	Name        string `json:"name"`
	Status      Status `json:"status"`
	Pid         int    `json:"pid,omitempty"`
	ContainerID string `json:"containerId,omitempty"`
	StartedAt   int64  `json:"startedAt,omitempty"`
	StoppedAt   int64  `json:"stoppedAt,omitempty"`
	ExitCode    *int   `json:"exitCode,omitempty"`
	Restarts    int    `json:"restarts"`
	Error       string `json:"error,omitempty"`
	Health      string `json:"health,omitempty"`
	// Watch is "" when the service has no `watch`, else active, paused or pending
	Watch     string   `json:"watch,omitempty"`
	WaitingOn []string `json:"waitingOn,omitempty"`
	// Adopted: attached to a container that was already running: quitting orbit leaves it running
	Adopted bool `json:"adopted,omitempty"`
	// Oneshot mirrors the config: a task that runs to completion, whose Exited means it finished OK
	Oneshot bool      `json:"oneshot,omitempty"`
	CPU     []float64 `json:"cpu"`
	Mem     []float64 `json:"mem"`
	// Resources is memory against its limit, and sustained growth; nil until there is something to say
	Resources *resources.Info `json:"resources,omitempty"`
}

// Options of New.
type Options struct {
	// StateDir overrides the per-project state directory (tests)
	StateDir string
	// Plugins are the plugins of the project (see plugins.ForProject); the supervisor starts and stops them.
	// Nil means none: tests do not pick up the plugins installed on the machine.
	Plugins *plugins.Manager
}

// StopOptions of Stop.
type StopOptions struct {
	// NoDependents leaves the services that depend on this one running
	NoDependents bool `json:"noDependents,omitempty"`
	// KeepAdopted only stops following an adopted container instead of stopping it
	KeepAdopted bool `json:"keepAdopted,omitempty"`
}

type runtimeInfo struct {
	runner         runner.Runner
	gen            int
	waiters        []chan bool
	healthTimer    *time.Timer
	restartTimer   *time.Timer
	watcher        *watch.FileWatcher
	stopDone       chan struct{}
	userStopping   bool
	adopted        bool
	backoff        time.Duration
	healthFailures int
	// logReady: `ready_when.log` already matched in this run (always true when the service has none)
	logReady   bool
	readyMatch func(string) bool
	// env is the environment the service was last started with (env files included), also given to its hooks
	env map[string]string
	// hookPid is the pre_start / post_stop hook process running right now; postStartPid tracks background post_start
	hookPid      int
	postStartPid int
	// postStop is closed when the post_stop of the previous run is over: a new start waits for it
	postStop chan struct{}
}

// Bus is a tiny synchronous publish / subscribe: handlers run on the goroutine that emits, so they must be quick.
type Bus[T any] struct {
	mu   sync.Mutex
	next int
	subs map[int]func(T)
}

// On registers fn; the returned function unregisters it.
func (b *Bus[T]) On(fn func(T)) (cancel func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subs == nil {
		b.subs = map[int]func(T){}
	}
	id := b.next
	b.next++
	b.subs[id] = fn
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.subs, id)
	}
}

// Emit calls every handler with v.
func (b *Bus[T]) Emit(v T) {
	b.mu.Lock()
	fns := make([]func(T), 0, len(b.subs))
	for _, f := range b.subs {
		fns = append(fns, f)
	}
	b.mu.Unlock()
	for _, f := range fns {
		f(v)
	}
}

// Supervisor runs the services of one project in this process.
type Supervisor struct {
	// Logs holds everything the services print
	Logs *logs.Store

	mu         sync.Mutex
	cfg        *config.OrbitConfig
	deps       graph.DepMap
	dependents map[string][]string
	order      []string
	states     map[string]*ServiceState
	rt         map[string]*runtimeInfo
	pending    *PendingConfig
	disposed   bool
	stateDir   string

	reloadMu  sync.Mutex
	persistMu sync.Mutex

	sampler    *metrics.ProcessSampler
	resHistory *resources.History
	sampling   bool
	stopMetric chan struct{}

	configWatcher *configWatch

	// plugins is never nil: a project without plugins has a manager with none
	plugins *plugins.Manager

	changeBus  Bus[string]
	configBus  Bus[config.ConfigDiff]
	pendingBus Bus[*PendingConfig]
}

// New makes a supervisor for cfg. Nothing runs until Init / Start.
func New(cfg *config.OrbitConfig, opts Options) *Supervisor {
	s := &Supervisor{
		Logs:       logs.NewStore(0, 0),
		cfg:        cfg,
		states:     map[string]*ServiceState{},
		rt:         map[string]*runtimeInfo{},
		sampler:    metrics.NewProcessSampler(),
		resHistory: resources.NewHistory(),
		stateDir:   opts.StateDir,
		plugins:    opts.Plugins,
	}
	if s.plugins == nil {
		s.plugins = plugins.NewManager(plugins.Options{})
	}
	if s.stateDir == "" {
		s.stateDir = state.Dir(cfg)
	}
	s.refreshGraphLocked()
	for _, name := range cfg.Order {
		s.initRuntimeLocked(name)
	}
	return s
}

func (s *Supervisor) refreshGraphLocked() {
	s.deps = s.cfg.DepMap()
	s.dependents = graph.DependentsMap(s.deps)
	s.order = graph.TopoOrder(s.deps, nil)
}

func (s *Supervisor) initRuntimeLocked(name string) {
	s.states[name] = &ServiceState{Name: name, Status: Stopped}
	rt := &runtimeInfo{backoff: time.Second, logReady: true}
	if rw := s.cfg.Services[name].ReadyWhen; rw != nil {
		rt.logReady = false
		rt.readyMatch, _ = config.CompileLogPattern(rw.Log)
	}
	s.rt[name] = rt
}

// ---------------------------------------------------------------- queries

func (s *Supervisor) StateDir() string { return s.stateDir }

// LogStore is where the services' output is kept.
func (s *Supervisor) LogStore() *logs.Store { return s.Logs }

func (s *Supervisor) Config() *config.OrbitConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func (s *Supervisor) ProjectName() string { return s.Config().Name }

// Names are the services in declaration order.
func (s *Supervisor) Names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.cfg.Order)
}

// Order is the services with dependencies first.
func (s *Supervisor) Order() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.order)
}

func (s *Supervisor) Deps() graph.DepMap {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deps
}

func (s *Supervisor) Dependents() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dependents
}

// Service is the configuration of a service; nil when there is none by that name.
func (s *Supervisor) Service(name string) *config.ServiceConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Services[name]
}

// State is a copy of the state of a service (the zero value for an unknown one).
func (s *Supervisor) State(name string) ServiceState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.states[name]; st != nil {
		return s.withConfig(*st)
	}
	return ServiceState{Name: name}
}

// withConfig fills in what a state takes from the config, which a reload may change. Callers hold s.mu.
func (s *Supervisor) withConfig(st ServiceState) ServiceState {
	if svc := s.cfg.Services[st.Name]; svc != nil {
		st.Oneshot = svc.Oneshot
	}
	return st
}

func (s *Supervisor) Snapshot() []ServiceState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ServiceState, 0, len(s.cfg.Order))
	for _, n := range s.cfg.Order {
		out = append(out, s.withConfig(*s.states[n]))
	}
	return out
}

// HistoryOf is up to an hour of cpu / memory in 10 s buckets, oldest first; sinceMs > 0 keeps only the last stretch.

func (s *Supervisor) isReadyLocked(name string, status Status) bool {
	svc := s.cfg.Services[name]
	return IsReadyStatus(status, svc != nil && svc.Oneshot)
}

// IsReady: ready to be depended on.
func (s *Supervisor) IsReady(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.states[name]
	return st != nil && s.isReadyLocked(name, st.Status)
}

func (s *Supervisor) IsUp(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isUpLocked(name)
}

func (s *Supervisor) isUpLocked(name string) bool {
	st := s.states[name]
	return st != nil && (IsUp(st.Status) || st.Status == Waiting)
}

func (s *Supervisor) RunningCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, name := range s.cfg.Order {
		if s.isUpLocked(name) || s.states[name].Status == Stopping {
			n++
		}
	}
	return n
}

// OwnedRunningCount is the running services this session started itself (the ones quitting will stop).
func (s *Supervisor) OwnedRunningCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, name := range s.cfg.Order {
		if (s.isUpLocked(name) || s.states[name].Status == Stopping) && !s.rt[name].adopted {
			n++
		}
	}
	return n
}

func (s *Supervisor) IsAdopted(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt := s.rt[name]
	return rt != nil && rt.adopted && s.isUpLocked(name)
}

func (s *Supervisor) Pending() *PendingConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending
}

// OnChange calls fn with the name of a service whose state changed ("" for a change of the whole project).
func (s *Supervisor) OnChange(fn func(name string)) (cancel func()) { return s.changeBus.On(fn) }

// OnConfig calls fn after a reload was applied.
func (s *Supervisor) OnConfig(fn func(config.ConfigDiff)) (cancel func()) { return s.configBus.On(fn) }

// OnConfigPending calls fn when orbit.yaml changed on disk (a diff or an error), or nil when it is back in sync.
func (s *Supervisor) OnConfigPending(fn func(*PendingConfig)) (cancel func()) {
	return s.pendingBus.On(fn)
}

// ServiceView adapts the state of a service for the desktop notifier.
func (s *Supervisor) ServiceView(name string) notify.ServiceView {
	st := s.State(name)
	return notify.ServiceView{Status: string(st.Status), Error: st.Error, Health: st.Health, Resources: st.Resources}
}

// ---------------------------------------------------------------- state plumbing

// apply mutates the state of a service. Call it with s.mu held; it returns what has to run once the lock is released.
func (s *Supervisor) apply(name string, fn func(*ServiceState)) func() {
	st := s.states[name]
	if st == nil {
		return func() {}
	}
	was := s.isReadyLocked(name, st.Status)
	fn(st)
	var waiters []chan bool
	if !was && s.isReadyLocked(name, st.Status) {
		if rt := s.rt[name]; rt != nil {
			waiters, rt.waiters = rt.waiters, nil
		}
	}
	return func() {
		for _, w := range waiters {
			w <- true
		}
		s.changeBus.Emit(name)
	}
}

func (s *Supervisor) update(name string, fn func(*ServiceState)) {
	s.mu.Lock()
	post := s.apply(name, fn)
	s.mu.Unlock()
	post()
}

// updateIfGen is update, but only while the run identified by gen is still the current one: an exit that raced with
// the caller bumps the generation, and must not be overwritten.
func (s *Supervisor) updateIfGen(name string, gen int, fn func(*ServiceState)) bool {
	s.mu.Lock()
	rt := s.rt[name]
	if rt == nil || rt.gen != gen {
		s.mu.Unlock()
		return false
	}
	post := s.apply(name, fn)
	s.mu.Unlock()
	post()
	return true
}

func (s *Supervisor) flushWaiters(name string, ready bool) {
	s.mu.Lock()
	var waiters []chan bool
	if rt := s.rt[name]; rt != nil {
		waiters, rt.waiters = rt.waiters, nil
	}
	s.mu.Unlock()
	for _, w := range waiters {
		w <- ready
	}
}

// waitReadyChan answers true once the service is ready, false as soon as it cannot become so.
func (s *Supervisor) waitReadyChan(name string) <-chan bool {
	ch := make(chan bool, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	st, rt := s.states[name], s.rt[name]
	switch {
	case st == nil || rt == nil:
		ch <- false
	case s.isReadyLocked(name, st.Status):
		ch <- true
	case isTerminal(st.Status):
		ch <- false
	default:
		rt.waiters = append(rt.waiters, ch)
	}
	return ch
}

func (s *Supervisor) isGen(name string, gen int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt := s.rt[name]
	return rt != nil && rt.gen == gen
}

func (s *Supervisor) fail(name, msg string, logIt bool) {
	if logIt {
		s.Log(name, "✖ "+msg)
	}
	s.update(name, func(st *ServiceState) { st.Status, st.Error, st.WaitingOn = Failed, msg, nil })
	s.flushWaiters(name, false)
}

// Log writes a line of orbit's own (system stream) into the service's log.
func (s *Supervisor) Log(name, text string) { s.Logs.Append(name, logs.System, text) }

// ClearLogs empties the logs of a service (or of all of them when name is "").
func (s *Supervisor) ClearLogs(name string) {
	s.Logs.Clear(name)
	s.changeBus.Emit(name)
}

// ---------------------------------------------------------------- lifecycle

// Init re-attaches to what is already running: containers, and processes a previous orbit session left behind
// (recorded in state.json). It starts the metrics loop and the watchers.
func (s *Supervisor) Init() error {
	s.startPlugins()
	s.mu.Lock()
	s.stopMetric = make(chan struct{})
	stop := s.stopMetric
	s.mu.Unlock()
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				s.sampleMetrics()
			}
		}
	}()

	saved := state.Read(s.stateDir).Services
	var wg sync.WaitGroup
	for _, name := range s.Names() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc := s.Service(name)
			if svc == nil {
				return
			}
			entry, hasEntry := saved[name]
			if svc.Type == config.TypeProcess && !hasEntry {
				return
			}
			r := s.makeRunner(name, svc, nil)
			var savedPtr *state.SavedService
			if hasEntry {
				savedPtr = &entry
			}
			attached, err := r.Attach(savedPtr)
			if err != nil || !attached {
				return
			}
			s.mu.Lock()
			rt := s.rt[name]
			if rt == nil || rt.runner != nil || s.disposed {
				s.mu.Unlock()
				return
			}
			rt.runner = r
			// populate env on re-attach so post_stop hooks and health.cmd see env_file + env vars
			if rt.env == nil {
				env := map[string]string{}
				if fromFiles, err := config.ReadEnvFiles(svc.EnvFiles); err == nil {
					for k, v := range fromFiles {
						env[k] = v
					}
				}
				for k, v := range svc.Env {
					env[k] = v
				}
				rt.env = env
			}
			// a container orbit did not start itself stays up when orbit quits; anything recorded in state.json is ours
			rt.adopted = config.IsCoreType(svc.Type) && svc.Type != config.TypeProcess && !hasEntry
			rt.logReady = true // it printed its line before we got here
			rt.gen++
			gen := rt.gen
			adopted := rt.adopted
			s.mu.Unlock()

			var msg string
			switch {
			case svc.Type == config.TypeExternal:
				msg = fmt.Sprintf("monitoring external service (%s)", svc.Health.Describe())
			case svc.Type == config.TypeProcess:
				msg = fmt.Sprintf("re-attached to running process (pid %d)", r.Pid())
			case !config.IsCoreType(svc.Type):
				msg = "re-attached to the running service"

			case adopted:
				msg = "attached to already running container (left running when orbit quits)"
			default:
				msg = "re-attached to running container"
			}
			s.Log(name, msg)
			status := Running
			if svc.Health != nil || (svc.Oneshot && svc.Type == config.TypeProcess) {
				status = Starting
			}
			startedAt := entry.StartedAt
			if startedAt == 0 {
				startedAt = time.Now().UnixMilli()
			}
			s.update(name, func(st *ServiceState) {
				st.Status, st.Pid, st.ContainerID, st.StartedAt, st.Adopted = status, r.Pid(), r.ContainerID(), startedAt, adopted
			})
			if !svc.Oneshot {
				s.scheduleHealth(name, gen, 0)
			}
		}()
	}
	// stop what was left running for services no longer in orbit.yaml
	known := s.Names()
	project := runner.ProjectOf(s.Config())
	for name, entry := range saved {
		if slices.Contains(known, name) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch {
			case entry.Pid != 0 && runner.StopLeftover(name, entry, state.Files(s.stateDir, name)):
				s.Logs.Append(name, logs.System, fmt.Sprintf("stopped pid %d: %s is no longer in orbit.yaml", entry.Pid, name))
			case entry.Pid == 0 && runner.RemoveLeftoverContainer(project, name):
				s.Logs.Append(name, logs.System, fmt.Sprintf("removed container %s: %s is no longer in orbit.yaml", runner.ContainerName(project.Scope, name), name))
			}
		}()
	}
	wg.Wait()
	s.persist()
	s.startWatchers()
	s.watchConfigFiles()
	return nil
}

// Start starts a service (and its dependencies first). It returns true once the service is ready.

// Plugins is the plugins of the project.
func (s *Supervisor) Plugins() plugins.Host { return s.plugins }

// startPlugins launches the plugins and tells them what happens to the services.
func (s *Supervisor) startPlugins() {
	s.plugins.Start()
	if s.plugins.Wants(protocol.EventState) {
		s.changeBus.On(func(name string) {
			if name == "" {
				return
			}
			st := s.State(name)
			s.plugins.Notify(protocol.Event{Kind: protocol.EventState, Service: name, Status: string(st.Status), Ready: s.IsReady(name)})
		})
	}
	if s.plugins.Wants(protocol.EventConfig) {
		s.configBus.On(func(config.ConfigDiff) {
			s.plugins.Notify(protocol.Event{Kind: protocol.EventConfig, Services: plugins.ServiceRefs(s.Config())})
		})
	}
	if s.plugins.Wants(protocol.EventLog) {
		s.Logs.OnLine(func(l logs.Line) {
			s.plugins.Notify(protocol.Event{Kind: protocol.EventLog, Service: l.Service, Stream: string(l.Stream), Text: l.Text})
		})
	}
}

// Dispose stops everything this session owns (adopted containers are only let go) and releases timers.
func (s *Supervisor) Dispose() {
	s.mu.Lock()
	s.disposed = true
	s.closeMetrics()
	s.mu.Unlock()
	s.closeWatchers()
	s.closeConfigWatchers()
	var wg sync.WaitGroup
	for _, n := range s.Names() {
		wg.Add(1)
		go func() { defer wg.Done(); s.Stop(n, StopOptions{KeepAdopted: true}) }()
	}
	wg.Wait()
	s.mu.Lock()
	for _, rt := range s.rt {
		if rt.healthTimer != nil {
			rt.healthTimer.Stop()
		}
		if rt.restartTimer != nil {
			rt.restartTimer.Stop()
		}
	}
	s.mu.Unlock()
	s.persist()
	s.plugins.Stop()
}

// Detach quits without stopping anything: it records what is running (state.json) and stops following it.
// Processes keep running in their own group; the next Init picks them up again.
func (s *Supervisor) Detach() {
	s.mu.Lock()
	s.disposed = true
	s.closeMetrics()
	s.mu.Unlock()
	s.closeWatchers()
	s.closeConfigWatchers()
	s.persist()
	s.mu.Lock()
	var runners []runner.Runner
	var waiters []chan bool
	for _, rt := range s.rt {
		if rt.healthTimer != nil {
			rt.healthTimer.Stop()
		}
		if rt.restartTimer != nil {
			rt.restartTimer.Stop()
		}
		rt.gen++
		if rt.runner != nil {
			runners = append(runners, rt.runner)
			rt.runner = nil
		}
		waiters = append(waiters, rt.waiters...)
		rt.waiters = nil
	}
	s.mu.Unlock()
	for _, r := range runners {
		r.Release()
	}
	for _, w := range waiters {
		w <- false
	}
	s.plugins.Stop()
}

// KillAllSync is the last resort on process exit: SIGKILL every process group we own. It does not wait.
func (s *Supervisor) KillAllSync() {
	s.mu.Lock()
	var runners []runner.Runner
	var hooksPids []int
	for _, rt := range s.rt {
		if rt.runner != nil {
			runners = append(runners, rt.runner)
		}
		if rt.hookPid != 0 {
			hooksPids = append(hooksPids, rt.hookPid)
		}
	}
	s.mu.Unlock()
	for _, r := range runners {
		r.KillSync()
	}
	for _, p := range hooksPids {
		platform.KillTree(p, syscall.SIGKILL)
	}
	s.plugins.KillSync()
}

// ToggleWatch pauses / resumes file watching of a service. It returns "" if the service has no `watch`.

// persist writes what this session owns and has running, for a later session to re-attach to.
func (s *Supervisor) persist() {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	type entry struct {
		name   string
		r      runner.Runner
		typ    config.ServiceType
		startd int64
	}
	s.mu.Lock()
	var entries []entry
	for _, name := range s.cfg.Order {
		rt := s.rt[name]
		if rt == nil || rt.runner == nil || rt.adopted {
			continue
		}
		entries = append(entries, entry{name, rt.runner, s.cfg.Services[name].Type, s.states[name].StartedAt})
	}
	dir := s.stateDir
	s.mu.Unlock()
	services := map[string]state.SavedService{}
	for _, e := range entries {
		pid := e.r.Pid()
		if e.typ == config.TypeProcess && pid == 0 {
			continue
		}
		started := e.startd
		if started == 0 {
			started = time.Now().UnixMilli()
		}
		services[e.name] = state.SavedService{Pid: pid, StartTime: e.r.StartTime(), StartedAt: started}
	}
	state.Write(dir, state.Saved{Services: services})
}

// Like is what the UI and the socket server need from a supervisor: implemented by Supervisor (services run in
// this process) and by ipc.Remote (they run in an `orbit daemon` and this one mirrors it over the socket).
type Like interface {
	Config() *config.OrbitConfig
	// Plugins is the plugins of the project: the ones running here, or the ones of the daemon
	Plugins() plugins.Host
	LogStore() *logs.Store
	Deps() graph.DepMap
	Dependents() map[string][]string
	Order() []string
	Names() []string
	StateDir() string
	Service(name string) *config.ServiceConfig
	State(name string) ServiceState
	Snapshot() []ServiceState
	// HistoryOf is up to an hour of cpu / memory in 10 s buckets, oldest first.
	HistoryOf(name string, sinceMs int64) ([]resources.Bucket, error)
	IsReady(name string) bool
	IsUp(name string) bool
	IsAdopted(name string) bool
	RunningCount() int
	// OwnedRunningCount is the running services this session started itself (the ones quitting will stop).
	OwnedRunningCount() int
	Init() error
	Start(name string) bool
	Stop(name string, opts StopOptions)
	Restart(name string) bool
	Toggle(name string)
	StartMany(names []string)
	StartAll()
	StopAll()
	ToggleWatch(name string) string
	ClearLogs(name string)
	Reload(next *config.OrbitConfig) (config.ConfigDiff, error)
	ReloadProfiles(profiles []string) (config.ConfigDiff, error)
	// Pending is a change in the config file nobody applied yet (or the error that stops it from loading).
	Pending() *PendingConfig
	// Dispose stops everything this session owns and lets go (a remote one asks its daemon to quit).
	Dispose()
	// Detach quits without stopping anything.
	Detach()
	// KillAllSync is the last resort on process exit; a remote supervisor must not touch the daemon's processes.
	KillAllSync()
	OnChange(fn func(name string)) (cancel func())
	OnConfig(fn func(config.ConfigDiff)) (cancel func())
	OnConfigPending(fn func(*PendingConfig)) (cancel func())
}

var _ Like = (*Supervisor)(nil)
