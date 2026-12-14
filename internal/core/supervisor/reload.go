package supervisor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/watch"
)

// ---------------------------------------------------------------- config reload

type configWatch struct {
	stop   chan struct{}
	timer  *time.Timer
	closed bool
	mu     sync.Mutex
}

// Reload applies a new config: it restarts the running services whose definition changed, stops the removed ones
// and starts the added ones that have `autostart`. Without next it re-reads the config file.
func (s *Supervisor) Reload(next *config.OrbitConfig) (config.ConfigDiff, error) {
	// one reload at a time: a second one diffs against the config the first one left
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	return s.applyConfig(next, nil)
}

// ReloadProfiles re-reads the config file with the given active profiles and applies the difference.
func (s *Supervisor) ReloadProfiles(profiles []string) (config.ConfigDiff, error) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	prev := s.Config()
	loaded, err := config.LoadConfig(config.LoadOptions{File: prev.File, Dir: prev.Root, AllowEmpty: true, Profiles: profiles, ProfilesSet: true})
	if err != nil {
		return config.ConfigDiff{}, err
	}
	return s.applyConfig(loaded, nil)
}

// applyConfig is Reload without the lock. The services in skip are not restarted even if they changed: they pick the
// new config up themselves (see movePort).
func (s *Supervisor) applyConfig(given *config.OrbitConfig, skip map[string]bool) (config.ConfigDiff, error) {
	prev := s.Config()
	loaded := given
	if loaded == nil {
		var err error
		loaded, err = config.LoadConfig(config.LoadOptions{File: prev.File, Dir: prev.Root, AllowEmpty: true, Profiles: prev.Profiles, ProfilesSet: true})
		if err != nil {
			return config.ConfigDiff{}, err
		}
	} else {
		if loaded.Services == nil {
			return config.ConfigDiff{}, fmt.Errorf("invalid config: missing services")
		}
		for _, name := range loaded.Order {
			if loaded.Services[name] == nil {
				return config.ConfigDiff{}, fmt.Errorf("invalid config: service %q is nil", name)
			}
		}
	}
	// the name is part of the state dir and the socket: it stays what this session started with
	n := *loaded
	n.Name = prev.Name
	next := &n
	diff := config.DiffConfig(prev, next)
	if loaded.Name != prev.Name {
		diff.NameChanged = &config.NameChange{From: prev.Name, To: loaded.Name}
	}
	s.mu.Lock()
	s.pending = nil
	s.mu.Unlock()
	if diff.IsEmpty() {
		s.configBus.Emit(diff)
		return diff, nil
	}

	var restart []string
	for _, name := range diff.RestartNames() {
		if s.IsUp(name) && !skip[name] {
			restart = append(restart, name)
		}
	}
	// with the old config: the stop_timeout and post_stop hooks of the version that was running
	var wg sync.WaitGroup
	for _, name := range append(slices.Clone(diff.Removed), restart...) {
		wg.Add(1)
		go func() { defer wg.Done(); s.Stop(name, StopOptions{NoDependents: true}) }()
	}
	wg.Wait()
	for _, name := range restart {
		s.Log(name, "↻ orbit.yaml changed — restarting")
	}

	resetWatch := map[string]bool{}
	for _, c := range diff.Changed {
		if slices.Contains(c.Fields, "watch") || slices.Contains(c.Fields, "cwd") {
			resetWatch[c.Name] = true
		}
	}
	for _, name := range diff.Removed {
		resetWatch[name] = true
	}
	var closing []*watch.FileWatcher
	s.mu.Lock()
	for name := range resetWatch {
		if rt := s.rt[name]; rt != nil && rt.watcher != nil {
			closing = append(closing, rt.watcher)
			rt.watcher = nil
		}
	}
	for _, name := range diff.Removed {
		if rt := s.rt[name]; rt != nil {
			rt.gen++
			if rt.healthTimer != nil {
				rt.healthTimer.Stop()
			}
			if rt.restartTimer != nil {
				rt.restartTimer.Stop()
			}
		}
		delete(s.states, name)
		delete(s.rt, name)
		s.resHistory.Clear(name)
	}
	// If a service changed from external to a runnable type, Stop() above skipped it: reset its monitor state so StartMany starts it.
	for _, name := range restart {
		if oldSvc := prev.Services[name]; oldSvc != nil && oldSvc.Type == config.TypeExternal {
			if rt := s.rt[name]; rt != nil {
				rt.gen++
				if rt.healthTimer != nil {
					rt.healthTimer.Stop()
					rt.healthTimer = nil
				}
				rt.runner = nil
				rt.adopted = false
			}
			if st := s.states[name]; st != nil {
				st.Status, st.Health, st.Adopted, st.Error = Stopped, "", false, ""
			}
		}
	}
	s.cfg = next
	s.refreshGraphLocked()
	for _, name := range diff.Added {
		s.initRuntimeLocked(name)
	}
	type reschedule struct {
		name string
		gen  int
	}
	var resched []reschedule
	var clearWatch []string
	var clearedHealth []string
	for _, c := range diff.Changed {
		rt := s.rt[c.Name]
		svc := next.Services[c.Name]
		if rt == nil || svc == nil {
			continue
		}
		if slices.Contains(c.Fields, "readyWhen") {
			rt.readyMatch = nil
			if svc.ReadyWhen != nil {
				rt.readyMatch, _ = config.CompileLogPattern(svc.ReadyWhen.Log)
			}
			if !s.isUpLocked(c.Name) {
				rt.logReady = svc.ReadyWhen == nil
			}
		}
		if slices.Contains(c.Fields, "health") && s.isUpLocked(c.Name) && !c.Restart {
			if svc.Health == nil {
				if rt.healthTimer != nil {
					rt.healthTimer.Stop()
					rt.healthTimer = nil
				}
				clearedHealth = append(clearedHealth, c.Name)
			} else if !svc.Oneshot {
				resched = append(resched, reschedule{c.Name, rt.gen})
			}
		}
		if svc.Watch == nil {
			clearWatch = append(clearWatch, c.Name)
		}
	}
	s.mu.Unlock()
	for _, w := range closing {
		w.Close()
	}
	for _, r := range resched {
		s.scheduleHealth(r.name, r.gen, 0)
	}
	for _, name := range clearedHealth {
		s.update(name, func(st *ServiceState) {
			st.Health = ""
			if st.Status == Healthy || st.Status == Unhealthy {
				st.Status = Running
			}
		})
	}
	for _, name := range clearWatch {
		s.update(name, func(st *ServiceState) { st.Watch = "" })
	}
	s.startWatchers()
	s.closeConfigWatchers()
	s.watchConfigFiles()
	s.persist()
	s.configBus.Emit(diff)
	s.changeBus.Emit("")

	toStart := slices.Clone(restart)
	for _, name := range diff.Added {
		if svc := next.Services[name]; svc.Autostart || svc.Type == config.TypeExternal {
			toStart = append(toStart, name)
		}
	}
	if len(toStart) > 0 {
		go s.StartMany(toStart)
	}
	return diff, nil
}

// configFiles are the files whose edit may change the config: the yaml, its local override, the .env that interpolates it, and the
// compose files with theirs.
func (s *Supervisor) configFiles() []string {
	cfg := s.Config()
	seen := map[string]bool{}
	var files []string
	add := func(f string) {
		if !seen[f] {
			seen[f] = true
			files = append(files, f)
		}
	}
	if cfg.File != "" {
		add(cfg.File)
		add(filepath.Join(cfg.Root, ".env"))
		// watched even when absent, so creating the override is noticed
		for _, name := range config.LocalConfigFilenames {
			add(filepath.Join(cfg.Root, name))
		}
	}
	for _, name := range cfg.Order {
		if f := cfg.Services[name].ComposeFile; f != "" {
			add(f)
			add(filepath.Join(filepath.Dir(f), ".env"))
		}
	}
	return files
}

// watchConfigFiles watches the config files; a change is diffed against the running config and offered, never
// applied by itself.
func (s *Supervisor) watchConfigFiles() {
	s.mu.Lock()
	if s.disposed || s.configWatcher != nil || s.cfg.File == "" {
		s.mu.Unlock()
		return
	}
	cw := &configWatch{stop: make(chan struct{})}
	s.configWatcher = cw
	s.mu.Unlock()

	check := func() {
		cw.mu.Lock()
		defer cw.mu.Unlock()
		if cw.closed {
			return
		}
		if cw.timer != nil {
			cw.timer.Stop()
		}
		cw.timer = time.AfterFunc(300*time.Millisecond, s.checkConfig)
	}
	stamp := func() string {
		var b strings.Builder
		for _, f := range s.configFiles() {
			if st, err := os.Stat(f); err == nil {
				fmt.Fprintf(&b, "%d:%d|", st.ModTime().UnixNano(), st.Size())
			} else {
				b.WriteString("|")
			}
		}
		return b.String()
	}
	// editors replace files instead of writing them, which kills a watcher on the file itself: watch the directories,
	// and back them up with a cheap stat poll (the OS watchers can miss events on network or bind mounts)
	watchDirs(s.configFiles(), cw.stop, check)
	last := stamp()
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-cw.stop:
				return
			case <-t.C:
				if now := stamp(); now != last {
					last = now
					check()
				}
			}
		}
	}()
}

func (s *Supervisor) closeConfigWatchers() {
	s.mu.Lock()
	cw := s.configWatcher
	s.configWatcher = nil
	s.mu.Unlock()
	if cw == nil {
		return
	}
	cw.mu.Lock()
	cw.closed = true
	if cw.timer != nil {
		cw.timer.Stop()
		cw.timer = nil
	}
	cw.mu.Unlock()
	close(cw.stop)
}

func (s *Supervisor) checkConfig() {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return
	}
	cur := s.cfg
	s.mu.Unlock()

	var pending *PendingConfig
	next, err := config.LoadConfig(config.LoadOptions{File: cur.File, Dir: cur.Root, AllowEmpty: true, Profiles: cur.Profiles, ProfilesSet: true, ReadOnly: true})
	if err != nil {
		pending = &PendingConfig{Error: err.Error()}
	} else {
		n := *next
		n.Name = cur.Name
		diff := config.DiffConfig(cur, &n)
		if next.Name != cur.Name {
			diff.NameChanged = &config.NameChange{From: cur.Name, To: next.Name}
		}
		if !diff.IsEmpty() {
			pending = &PendingConfig{Diff: &diff}
		}
	}
	a, _ := json.Marshal(pending)
	s.mu.Lock()
	if s.disposed || s.cfg != cur {
		s.mu.Unlock()
		return
	}
	b, _ := json.Marshal(s.pending)
	if string(a) == string(b) {
		s.mu.Unlock()
		return
	}
	s.pending = pending
	s.mu.Unlock()
	s.pendingBus.Emit(pending)
	s.changeBus.Emit("")
}
