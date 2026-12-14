package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/platform"
)

// Every load of a project (the daemon, the TUI, each CLI command) must agree on the ports `port: auto` chose, and a
// port in use by the project's own running service is no longer free, so the choice is remembered in the state dir.
func init() {
	config.AutoPorts = AutoPorts
	config.PeekAutoPorts = PeekAutoPorts
}

// PeekAutoPorts reads any already-remembered ports without creating files or persisting new picks.
func PeekAutoPorts(root, project string, wanted []string, reserved map[int]bool) (map[string]int, error) {
	saved := ReadPorts(DirOf(root, project))
	taken := map[int]bool{}
	for p := range reserved {
		taken[p] = true
	}
	for _, p := range saved {
		taken[p] = true
	}
	out := map[string]int{}
	for _, name := range wanted {
		if p, ok := saved[name]; ok && p > 0 && !reserved[p] {
			out[name] = p
			continue
		}
		p, err := pick(root, name, taken)
		if err != nil {
			return nil, err
		}
		taken[p], out[name] = true, p
	}
	return out, nil
}

// AutoPorts is config.AutoPorts backed by <state dir>/ports.json: a service keeps the port it was given the first
// time, whether or not it is free now (it may be the service itself that holds it; the supervisor moves it when it
// finds someone else does, see ReassignPort).
func AutoPorts(root, project string, wanted []string, reserved map[int]bool) (map[string]int, error) {
	out := map[string]int{}
	err := withPorts(DirOf(root, project), func(saved map[string]int) (bool, error) {
		taken := map[int]bool{}
		for p := range reserved {
			taken[p] = true
		}
		for _, p := range saved {
			taken[p] = true
		}
		changed := false
		for _, name := range wanted {
			if p, ok := saved[name]; ok && p > 0 && !reserved[p] {
				out[name] = p
				continue
			}
			// first time, or the project now uses that port for something else
			p, err := pick(root, name, taken)
			if err != nil {
				return false, err
			}
			saved[name], taken[p], out[name], changed = p, true, p, true
		}
		return changed, nil
	})
	return out, err
}

// ReassignPort gives service a new `port: auto` port, other than the ones in avoid and the ones the project's other
// services were given, and remembers it. The next load of the config hands it out.
func ReassignPort(root, project, service string, avoid map[int]bool) (int, error) {
	var port int
	err := withPorts(DirOf(root, project), func(saved map[string]int) (bool, error) {
		taken := map[int]bool{}
		for p := range avoid {
			taken[p] = true
		}
		for _, p := range saved {
			taken[p] = true
		}
		p, err := pick(root, service, taken)
		if err != nil {
			return false, err
		}
		saved[service], port = p, p
		return true, nil
	})
	return port, err
}

func pick(root, service string, taken map[int]bool) (int, error) {
	if p := config.PickPort(root+"\x00"+service, taken); p != 0 {
		return p, nil
	}
	return 0, fmt.Errorf("no free port between %d and %d", config.AutoPortMin, config.AutoPortMax)
}

// withPorts runs fn on the saved ports of the project in dir, holding a lock so that two orbits loading the same
// project for the first time do not pick different ports; when fn reports a change, the ports are saved.
func withPorts(dir string, fn func(saved map[string]int) (changed bool, err error)) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "ports.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := platform.LockFile(lock); err != nil {
		return err
	}
	defer platform.UnlockFile(lock)
	saved := ReadPorts(dir)
	changed, err := fn(saved)
	if err != nil || !changed {
		return err
	}
	return writePorts(dir, saved)
}

// ReadPorts are the ports `port: auto` gave the services of the project in dir (service → port).
func ReadPorts(dir string) map[string]int {
	out := map[string]int{}
	if data, err := os.ReadFile(filepath.Join(dir, "ports.json")); err == nil {
		json.Unmarshal(data, &out)
	}
	return out
}

func writePorts(dir string, ports map[string]int) error {
	data, err := json.MarshalIndent(ports, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(dir, "ports.json", data)
}
