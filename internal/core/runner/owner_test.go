//go:build !windows

package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/logs"
)

// fakeDocker puts a `docker` on PATH that logs its arguments and answers `inspect` with label (or fails when label is
// "-"). It returns the log of the calls.
func fakeDocker(t *testing.T, label string) func() string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := `#!/bin/sh
echo "$*" >> "` + calls + `"
if [ "$1" = inspect ]; then
  [ "$FAKE_LABEL" = "-" ] && exit 1
  echo "$FAKE_LABEL"
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_LABEL", label)
	return func() string { data, _ := os.ReadFile(calls); return string(data) }
}

func TestForeignContainer(t *testing.T) {
	p := Project{Scope: "shop", Root: "/work/shop"}
	for label, want := range map[string]string{
		"/work/shop":   "",
		"":             "", // made by an orbit that did not label its containers
		"<no value>":   "",
		"-":            "", // no such container
		"/other/clone": "/other/clone",
	} {
		fakeDocker(t, label)
		if got := ForeignContainer(p, "db"); got != want {
			t.Errorf("label %q: ForeignContainer = %q, want %q", label, got, want)
		}
	}
}

func TestAContainerOfAnotherCopyIsNeverTouched(t *testing.T) {
	calls := fakeDocker(t, "/other/clone")
	p := Project{Scope: "shop", Root: "/work/shop"}
	svc := &config.ServiceConfig{Name: "db", Type: config.TypeDocker, Image: "postgres"}
	r := newDocker(svc, p, Callbacks{Log: func(logs.Stream, string) {}})
	err := r.Start()
	if err == nil || !strings.Contains(err.Error(), "belongs to the orbit project in /other/clone") {
		t.Fatalf("start = %v", err)
	}
	if attached, _ := r.Attach(nil); attached {
		t.Fatal("attached to the other copy's container")
	}
	if RemoveContainer(p, "db") || RemoveLeftoverContainer(p, "db") {
		t.Fatal("removed the other copy's container")
	}
	if log := calls(); strings.Contains(log, "rm") || strings.Contains(log, "run") {
		t.Fatalf("docker calls:\n%s", log)
	}
}

func TestOwnContainersAreLabelledAndRemoved(t *testing.T) {
	calls := fakeDocker(t, "/work/shop")
	p := Project{Scope: "shop-feat-x", Root: "/work/shop"}
	if !RemoveContainer(p, "db") {
		t.Fatal("did not remove its own container")
	}
	if log := calls(); !strings.Contains(log, "rm -f orbit-shop-feat-x-db") {
		t.Fatalf("docker calls:\n%s", log)
	}
	svc := &config.ServiceConfig{Name: "db", Type: config.TypeDocker, Image: "postgres"}
	r := newDocker(svc, p, Callbacks{Log: func(logs.Stream, string) {}})
	r.Start() // the fake prints no container id, so it fails after `docker run`
	if log := calls(); !strings.Contains(log, "run -d --name orbit-shop-feat-x-db --label orbit.service=db --label orbit.root=/work/shop") {
		t.Fatalf("docker calls:\n%s", log)
	}
}
