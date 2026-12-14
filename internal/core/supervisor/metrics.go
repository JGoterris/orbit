package supervisor

import (
	"fmt"
	"time"

	"github.com/JGoterris/orbit/internal/core/metrics"
	"github.com/JGoterris/orbit/internal/core/resources"
)

func (s *Supervisor) HistoryOf(name string, sinceMs int64) ([]resources.Bucket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Services[name] == nil {
		return nil, fmt.Errorf("unknown service %s", name)
	}
	return s.resHistory.Buckets(name, sinceMs, time.Now().UnixMilli()), nil
}

func (s *Supervisor) closeMetrics() {
	if s.stopMetric != nil {
		close(s.stopMetric)
		s.stopMetric = nil
	}
}

// assess is the `resources` of a service after a sample; the previous object when nothing changed (no needless
// re-render / broadcast).
func (s *Supervisor) assess(name string, mem float64, containerLimit int64) *resources.Info {
	s.mu.Lock()
	st := s.states[name]
	svc := s.cfg.Services[name]
	if st == nil || svc == nil {
		s.mu.Unlock()
		return nil
	}
	prev := st.Resources
	started := st.StartedAt
	var buckets []resources.Bucket
	if svc.LeakDetection {
		all := s.resHistory.Buckets(name, 0, 0)
		since := started - 10_000
		for _, b := range all {
			if b.T >= since {
				buckets = append(buckets, b)
			}
		}
	}
	s.mu.Unlock()

	memLimit := svc.MemLimit
	if memLimit == 0 {
		memLimit = containerLimit
	}
	var prevLevel resources.MemLevel
	if prev != nil {
		prevLevel = prev.Level
	}
	level := resources.Level(mem, memLimit, prevLevel)
	var leak *resources.Leak
	if svc.LeakDetection {
		leak = resources.DetectLeak(buckets, memLimit)
	}
	// the estimate moves every sample; only a leak that appears, disappears or changes a lot is news
	keep := leak
	if prev != nil && prev.Leak != nil && leak != nil && absf(leak.PerMin-prev.Leak.PerMin) < prev.Leak.PerMin*0.25 {
		keep = prev.Leak
	}
	if memLimit == 0 && level == resources.LevelNone && keep == nil {
		return nil
	}
	if prev != nil && prev.MemLimit == memLimit && prev.Level == level && prev.Leak == keep {
		return prev
	}
	return &resources.Info{MemLimit: memLimit, Level: level, Leak: keep}
}

func absf(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

func (s *Supervisor) sampleMetrics() {
	s.mu.Lock()
	if s.sampling {
		s.mu.Unlock()
		return
	}
	s.sampling = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.sampling = false
		s.mu.Unlock()
	}()

	type target struct {
		name string
		pid  int
		cid  string
	}
	var procs, containers []target
	s.mu.Lock()
	for _, name := range s.cfg.Order {
		st := s.states[name]
		if st == nil || !IsUp(st.Status) {
			continue
		}
		switch {
		case st.Pid != 0:
			procs = append(procs, target{name: name, pid: st.Pid})
		case st.ContainerID != "":
			containers = append(containers, target{name: name, cid: st.ContainerID})
		}
	}
	s.mu.Unlock()

	push := func(name string, cpu, mem float64, containerLimit int64) {
		s.mu.Lock()
		s.resHistory.Push(name, cpu, mem, time.Now().UnixMilli())
		s.mu.Unlock()
		info := s.assess(name, mem, containerLimit)
		s.update(name, func(st *ServiceState) {
			st.CPU = appendCapped(st.CPU, cpu)
			st.Mem = appendCapped(st.Mem, mem)
			st.Resources = info
		})
	}
	roots := make([]int, len(procs))
	for i, t := range procs {
		roots[i] = t.pid
	}
	samples := s.sampler.Sample(roots)
	for _, t := range procs {
		if smp, ok := samples[t.pid]; ok {
			push(t.name, smp.Cpu, smp.Mem, 0)
		}
	}
	if len(containers) > 0 {
		ids := make([]string, len(containers))
		for i, t := range containers {
			ids[i] = t.cid
		}
		cs := metrics.SampleContainers(ids)
		for _, t := range containers {
			if smp, ok := cs[t.cid]; ok && IsUp(s.State(t.name).Status) {
				push(t.name, smp.Cpu, smp.Mem, smp.Limit)
			}
		}
	}
}

func appendCapped(list []float64, v float64) []float64 {
	out := make([]float64, 0, min(len(list)+1, History))
	if len(list) >= History {
		list = list[len(list)-History+1:]
	}
	out = append(out, list...)
	return append(out, v)
}
