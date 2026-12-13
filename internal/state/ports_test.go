package state

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/JGoterris/orbit/internal/config"
)

func TestAutoPortsAreRemembered(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	first, err := AutoPorts(root, "demo", []string{"api", "web"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	api, web := first["api"], first["web"]
	if api == web || api < config.AutoPortMin || api > config.AutoPortMax || web < config.AutoPortMin || web > config.AutoPortMax {
		t.Fatalf("ports = %v", first)
	}
	if saved := ReadPorts(DirOf(root, "demo")); saved["api"] != api || saved["web"] != web {
		t.Fatalf("saved = %v", saved)
	}

	// a port in use (by the service itself, say) is kept; a new service gets one of its own
	again, err := AutoPorts(root, "demo", []string{"web", "api", "worker"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again["api"] != api || again["web"] != web || again["worker"] == api || again["worker"] == web || again["worker"] == 0 {
		t.Fatalf("again = %v, first = %v", again, first)
	}

	// the project now uses api's port for a fixed `port:`: api moves
	moved, err := AutoPorts(root, "demo", []string{"api"}, map[int]bool{api: true})
	if err != nil {
		t.Fatal(err)
	}
	if moved["api"] == api || moved["api"] == web || moved["api"] == again["worker"] {
		t.Fatalf("moved = %v", moved)
	}
}

func TestLoadConfigUsesRememberedPorts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "orbit.yaml"), []byte("name: demo\nservices:\n  api: { cmd: api, port: auto, env: { PORT: '${services.api.port}' } }\n"), 0o644)
	load := func() *config.ServiceConfig {
		cfg, err := config.LoadConfig(config.LoadOptions{Dir: root, Env: map[string]string{}})
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Services["api"]
	}
	a := load()
	b := load()
	if a.Port == 0 || a.Port != b.Port || !b.AutoPort {
		t.Fatalf("first %d, second %d", a.Port, b.Port)
	}
	if b.Env["PORT"] != strconv.Itoa(a.Port) {
		t.Fatalf("PORT = %q, want %d", b.Env["PORT"], a.Port)
	}
}

func TestReassignPortMovesOnlyThatService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	first, err := AutoPorts(root, "demo", []string{"api", "web"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ReassignPort(root, "demo", "api", map[int]bool{first["api"]: true})
	if err != nil {
		t.Fatal(err)
	}
	if p == first["api"] || p == first["web"] {
		t.Fatalf("new port %d, before %v", p, first)
	}
	again, _ := AutoPorts(root, "demo", []string{"api", "web"}, nil)
	if again["api"] != p || again["web"] != first["web"] {
		t.Fatalf("after the move = %v, want api %d and web %d", again, p, first["web"])
	}
}
