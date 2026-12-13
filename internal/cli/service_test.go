package cli

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JGoterris/orbit/internal/config"
)

func captureStdout(t *testing.T, f func() int) (string, int) {
	t.Helper()
	r, w, _ := os.Pipe()
	stdout := os.Stdout
	os.Stdout = w
	code := f()
	os.Stdout = stdout
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out), code
}

func envProject(t *testing.T) *config.OrbitConfig {
	root := t.TempDir()
	envFile := filepath.Join(root, ".env")
	os.WriteFile(envFile, []byte("API_TOKEN=s3cret\nPORT=3000\n"), 0o644)
	return &config.OrbitConfig{Root: root, Name: "demo", Order: []string{"api"}, Services: map[string]*config.ServiceConfig{
		"api": {Name: "api", Type: config.TypeProcess, Cwd: root, Env: map[string]string{"PORT": "4000", "MSG": "a\nb"},
			EnvFiles: []config.EnvFileRef{{Path: envFile}}},
	}}
}

// `orbit env` prints what `e` shows: inline over the env files, secrets masked until --reveal.
func TestEnvMasksSecretsUntilReveal(t *testing.T) {
	cfg := envProject(t)
	out, code := captureStdout(t, func() int { return RunEnv(cfg, "api", false, false) })
	if want := "API_TOKEN=••••••\nMSG=a\\nb\nPORT=4000\n"; code != 0 || out != want {
		t.Fatalf("out = %q (code %d), want %q", out, code, want)
	}
	out, _ = captureStdout(t, func() int { return RunEnv(cfg, "api", true, false) })
	if !strings.Contains(out, "API_TOKEN=s3cret\n") {
		t.Fatalf("--reveal: %q", out)
	}
	out, _ = captureStdout(t, func() int { return RunEnv(cfg, "api", false, true) })
	var got []envJSON
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != 3 {
		t.Fatalf("json: %q (%v)", out, err)
	}
	if got[0] != (envJSON{Key: "API_TOKEN", Value: masked, Source: ".env", Secret: true}) || got[2] != (envJSON{Key: "PORT", Value: "4000", Source: "inline"}) {
		t.Fatalf("json = %+v", got)
	}
	if code := RunEnv(cfg, "nope", false, false); code != 1 {
		t.Fatalf("unknown service: code %d", code)
	}
}

func TestBrowseNeedsAPortOrURL(t *testing.T) {
	cfg := envProject(t)
	if code := RunBrowse(cfg, "api"); code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
}
