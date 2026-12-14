package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func captureRun(t *testing.T, args []string) (stdout, stderr string, code int) {
	t.Helper()
	t.Setenv("ORBIT_NO_PLUGINS", "1")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	oldOut, oldErr := os.Stdout, os.Stderr
	ro, wo, _ := os.Pipe()
	re, we, _ := os.Pipe()
	os.Stdout, os.Stderr = wo, we
	code = run(args)
	wo.Close()
	we.Close()
	os.Stdout, os.Stderr = oldOut, oldErr

	bo, _ := io.ReadAll(ro)
	be, _ := io.ReadAll(re)
	ro.Close()
	re.Close()
	return string(bo), string(be), code
}

func TestRunVersionHelpAndUsageErrors(t *testing.T) {
	out, _, code := captureRun(t, []string{"--version"})
	if code != 0 || !strings.HasPrefix(out, "orbit ") {
		t.Fatalf("--version = (%d, %q)", code, out)
	}
	out, _, code = captureRun(t, []string{"--help"})
	if code != 0 || !strings.Contains(out, "orbit") {
		t.Fatalf("--help = (%d, %q)", code, out)
	}
	_, errOut, code := captureRun(t, []string{"--definitely-invalid"})
	if code != 1 || !strings.Contains(errOut, "unknown option") {
		t.Fatalf("bad flag = (%d, %q)", code, errOut)
	}
	_, errOut, code = captureRun(t, []string{"logs", "-n", "-5"})
	if code != 1 || !strings.Contains(errOut, "non-negative") {
		t.Fatalf("negative lines = (%d, %q)", code, errOut)
	}
	_, errOut, code = captureRun(t, []string{"daemon", "--idle", "not-a-number"})
	if code != 1 || !strings.Contains(errOut, "--idle expects") {
		t.Fatalf("bad idle = (%d, %q)", code, errOut)
	}
}

func TestRunValidateListGraphAndEnvOnTempProject(t *testing.T) {
	dir := t.TempDir()
	yaml := "name: demo\nservices:\n  db:\n    cmd: sleep 1\n  api:\n    cmd: sleep 1\n    depends_on: [db]\n    env:\n      FOO: bar\n"
	if err := os.WriteFile(filepath.Join(dir, "orbit.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	if out, errOut, code := captureRun(t, []string{"validate", dir}); code != 0 {
		t.Fatalf("validate = %d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code := captureRun(t, []string{"ls", "-c", filepath.Join(dir, "orbit.yaml")})
	if code != 0 || !strings.Contains(out, "api") || !strings.Contains(out, "db") {
		t.Fatalf("ls = %d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = captureRun(t, []string{"graph", "-c", filepath.Join(dir, "orbit.yaml")})
	if code != 0 || !strings.Contains(out, "api") {
		t.Fatalf("graph = %d out=%q err=%q", code, out, errOut)
	}
	out, errOut, code = captureRun(t, []string{"env", "api", "--json", "-c", filepath.Join(dir, "orbit.yaml")})
	if code != 0 || !strings.Contains(out, "FOO") {
		t.Fatalf("env = %d out=%q err=%q", code, out, errOut)
	}
}
