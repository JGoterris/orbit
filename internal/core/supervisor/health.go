package supervisor

import (
	"context"
	"fmt"
	"time"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/health"
)

// checkExternal is Start for an external service: check it now. It returns true once it answers (false after
// `start_timeout`).
func (s *Supervisor) checkExternal(name string) bool {
	svc := s.Service(name)
	if svc == nil {
		return false
	}
	s.mu.Lock()
	rt := s.rt[name]
	if rt == nil || s.disposed {
		s.mu.Unlock()
		return false
	}
	needInit := rt.runner == nil
	if needInit {
		// not being monitored yet (Init did not run)
		rt.runner = s.newRunnerLocked(name, svc, nil)
		rt.adopted = true
		rt.gen++
	}
	gen := rt.gen
	s.mu.Unlock()
	if needInit {
		s.update(name, func(st *ServiceState) {
			st.Status, st.StartedAt, st.Adopted, st.Error = Starting, time.Now().UnixMilli(), true, ""
		})
	}
	s.scheduleHealth(name, gen, 0)
	timeout := time.Duration(svc.StartTimeout) * time.Millisecond
	select {
	case ready := <-s.waitReadyChan(name):
		return ready
	case <-time.After(timeout):
		if s.IsReady(name) {
			return true
		}
		detail := s.State(name).Health
		if detail != "" {
			detail = ": " + detail
		}
		s.Log(name, fmt.Sprintf("not reachable after %ds (%s%s)", (svc.StartTimeout+500)/1000, svc.Health.Describe(), detail))
		s.flushWaiters(name, false)
		return false
	}
}

// onLogReady: the service printed its `ready_when.log` line: ready now, or as soon as its health check passes.
func (s *Supervisor) onLogReady(name string) {
	s.mu.Lock()
	rt := s.rt[name]
	svc := s.cfg.Services[name]
	if rt == nil || svc == nil || rt.logReady {
		s.mu.Unlock()
		return
	}
	rt.logReady = true
	gen := rt.gen
	status := s.states[name].Status
	s.mu.Unlock()
	s.Log(name, fmt.Sprintf("ready (log matched %q)", svc.ReadyWhen.Log))
	if svc.Health != nil {
		s.scheduleHealth(name, gen, 0)
	} else if status == Starting || status == Unhealthy {
		s.updateIfGen(name, gen, func(st *ServiceState) { st.Status, st.Error = Running, "" })
	}
}

func (s *Supervisor) scheduleHealth(name string, gen int, delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	svc, rt := s.cfg.Services[name], s.rt[name]
	if s.disposed || svc == nil || svc.Health == nil || svc.Oneshot || rt == nil || rt.gen != gen {
		return
	}
	if rt.healthTimer != nil {
		rt.healthTimer.Stop()
	}
	rt.healthTimer = time.AfterFunc(delay, func() { s.healthTick(name, gen) })
}

func (s *Supervisor) healthTick(name string, gen int) {
	s.mu.Lock()
	svc, rt := s.cfg.Services[name], s.rt[name]
	if s.disposed || svc == nil || rt == nil || rt.gen != gen || rt.runner == nil || svc.Health == nil {
		s.mu.Unlock()
		return
	}
	r := rt.runner
	env := rt.env
	s.mu.Unlock()

	res := health.CheckContext(context.Background(), svc.Health, svc, env, r.ContainerID())

	s.mu.Lock()
	rt = s.rt[name]
	if s.disposed || rt == nil || rt.gen != gen || rt.runner == nil {
		s.mu.Unlock()
		return
	}
	st := *s.states[name]
	logReady := rt.logReady
	var failures int
	if res.OK {
		if logReady {
			rt.healthFailures = 0
		}
	} else {
		rt.healthFailures++
		failures = rt.healthFailures
	}
	s.mu.Unlock()

	switch {
	case res.OK && !logReady:
		// up, but still waiting for its log line
		if st.Health != res.Detail {
			s.updateIfGen(name, gen, func(st *ServiceState) { st.Health = res.Detail })
		}
	case res.OK:
		if st.Status != Healthy {
			if s.updateIfGen(name, gen, func(st *ServiceState) { st.Status, st.Health, st.Error = Healthy, res.Detail, "" }) {
				s.Log(name, fmt.Sprintf("healthy (%s: %s)", svc.Health.Describe(), res.Detail))
			}
		} else if st.Health != res.Detail {
			s.updateIfGen(name, gen, func(st *ServiceState) { st.Health = res.Detail })
		}
	case svc.Type == config.TypeExternal && st.Status == Starting:
		// nothing else will ever move an external service out of "starting"
		if s.updateIfGen(name, gen, func(st *ServiceState) { st.Status, st.Health = Unhealthy, res.Detail }) {
			s.Log(name, "unreachable: "+res.Detail)
		}
	case st.Status == Healthy && failures >= 3:
		// a service that was healthy needs a few consecutive failures to be marked unhealthy
		if s.updateIfGen(name, gen, func(st *ServiceState) { st.Status, st.Health = Unhealthy, res.Detail }) {
			s.Log(name, "health check failing: "+res.Detail)
		}
	case st.Health != res.Detail:
		s.updateIfGen(name, gen, func(st *ServiceState) { st.Health = res.Detail })
	}

	// poll faster while starting
	next := time.Duration(svc.Health.Interval) * time.Millisecond
	if s.State(name).Status == Starting {
		next = min(next, time.Second)
	}
	s.scheduleHealth(name, gen, next)
}
