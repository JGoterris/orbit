package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/platform"
)

// Every load of a project (the daemon, the TUI, each CLI command) must agree on the ports `port: auto` chose, and a
// port in use by the project's own running service is no longer free, so the choice is remembered in the state dir.
func init() { config.AutoPorts = AutoPorts }

// AutoPorts is config.AutoPorts backed by <state dir>/ports.json: a service keeps the port it was given the first
// time, whether or not it is free now (it may be the service itself that holds it).
func AutoPorts(root, project string, wanted []string, reserved map[int]bool) (map[string]int, error) {
	dir := DirOf(root, project)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// two orbits loading the same project for the first time must not pick different ports
	lock, err := os.OpenFile(filepath.Join(dir, "ports.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := platform.LockFile(lock); err != nil {
		return nil, err
	}
	defer platform.UnlockFile(lock)

	saved := ReadPorts(dir)
	taken := map[int]bool{}
	for p := range reserved {
		taken[p] = true
	}
	for _, p := range saved {
		taken[p] = true
	}
	out := map[string]int{}
	changed := false
	for _, name := range wanted {
		if p, ok := saved[name]; ok && p > 0 && !reserved[p] {
			out[name] = p
			continue
		}
		// first time, or the project now uses that port for something else
		p := config.PickPort(root+"\x00"+name, taken)
		if p == 0 {
			return nil, fmt.Errorf("no free port between %d and %d", config.AutoPortMin, config.AutoPortMax)
		}
		saved[name] = p
		taken[p] = true
		out[name] = p
		changed = true
	}
	if changed {
		if err := writePorts(dir, saved); err != nil {
			return nil, err
		}
	}
	return out, nil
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
	tmp := filepath.Join(dir, "ports.json."+strconv.Itoa(os.Getpid())+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, "ports.json")); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
