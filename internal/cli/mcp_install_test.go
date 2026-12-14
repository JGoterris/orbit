package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSetJSONEntryKeepsTheRestOfTheFile(t *testing.T) {
	doc := []byte(`{"theme": "dark", "mcpServers": {"other": {"command": "x"}}, "zeta": [1, 2]}`)
	out, err := setJSONEntry(doc, "mcpServers", "orbit", map[string]any{"command": "orbit", "args": []string{"mcp"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "theme": "dark",
  "mcpServers": {
    "other": {
      "command": "x"
    },
    "orbit": {
      "args": [
        "mcp"
      ],
      "command": "orbit"
    }
  },
  "zeta": [
    1,
    2
  ]
}
`
	if string(out) != want {
		t.Fatalf("got\n%s", out)
	}
	// already there: the file is left alone
	again, err := setJSONEntry(out, "mcpServers", "orbit", map[string]any{"command": "orbit", "args": []string{"mcp"}})
	if err != nil || string(again) != string(out) {
		t.Fatalf("second write changed the file: %v\n%s", err, again)
	}
	// another command replaces it
	moved, _ := setJSONEntry(out, "mcpServers", "orbit", map[string]any{"command": "/opt/orbit", "args": []string{"mcp"}})
	if !strings.Contains(string(moved), `"command": "/opt/orbit"`) || strings.Count(string(moved), `"orbit": {`) != 1 {
		t.Fatalf("replace:\n%s", moved)
	}
}

func TestSetJSONEntryOnAnEmptyOrBrokenFile(t *testing.T) {
	out, err := setJSONEntry(nil, "servers", "orbit", map[string]any{"type": "stdio"})
	if err != nil || string(out) != "{\n  \"servers\": {\n    \"orbit\": {\n      \"type\": \"stdio\"\n    }\n  }\n}\n" {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := setJSONEntry([]byte("{\n  // a comment\n  \"a\": 1\n}"), "servers", "orbit", 1); err == nil {
		t.Fatal("a file with comments was rewritten")
	}
	if _, err := setJSONEntry([]byte(`{"servers": 3}`), "servers", "orbit", 1); err == nil {
		t.Fatal("servers that is not an object was overwritten")
	}
	if _, err := setJSONEntry([]byte(`[1]`), "servers", "orbit", 1); err == nil {
		t.Fatal("an array was taken for an object")
	}
}

func TestWriteCodexServer(t *testing.T) {
	out, _ := writeCodexServer(nil, "orbit")
	if string(out) != "[mcp_servers.orbit]\ncommand = \"orbit\"\nargs = [\"mcp\"]\n" {
		t.Fatalf("new file:\n%s", out)
	}
	doc := "model = \"o3\"\n\n[mcp_servers.orbit]\ncommand = \"/old/orbit\"\nargs = [\n  \"mcp\",\n]\nstartup_timeout_sec = 20\n\n[mcp_servers.orbit.env]\nA = \"1\"\n\n[profiles.x]\nmodel = \"y\"\n"
	out, _ = writeCodexServer([]byte(doc), `C:\bin\orbit.exe`)
	want := "model = \"o3\"\n\n[mcp_servers.orbit]\ncommand = \"C:\\\\bin\\\\orbit.exe\"\nargs = [\"mcp\"]\nstartup_timeout_sec = 20\n\n[mcp_servers.orbit.env]\nA = \"1\"\n\n[profiles.x]\nmodel = \"y\"\n"
	if string(out) != want {
		t.Fatalf("replace:\n%s\nwant:\n%s", out, want)
	}
	if again, _ := writeCodexServer(out, `C:\bin\orbit.exe`); string(again) != string(out) {
		t.Fatalf("second write changed the file:\n%s", again)
	}
	appended, _ := writeCodexServer([]byte("model = \"o3\""), "orbit")
	if string(appended) != "model = \"o3\"\n\n[mcp_servers.orbit]\ncommand = \"orbit\"\nargs = [\"mcp\"]\n" {
		t.Fatalf("append:\n%s", appended)
	}
}

func TestMCPInstallWritesTheAgentConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	file := filepath.Join(home, ".cursor", "mcp.json")
	os.MkdirAll(filepath.Dir(file), 0o755)
	os.WriteFile(file, []byte(`{"mcpServers": {"db": {"command": "pg-mcp"}}}`), 0o600)

	out, code := captureStdout(t, func() int { return RunMCPCommand([]string{"install", "cursor"}) })
	if code != 0 || !strings.Contains(out, "orbit added to the MCP servers of Cursor") {
		t.Fatalf("%d %s", code, out)
	}
	var doc struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	b, _ := os.ReadFile(file)
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	orbit := doc.MCPServers["orbit"]
	if doc.MCPServers["db"].Command != "pg-mcp" || orbit.Command == "" || strings.Join(orbit.Args, " ") != "mcp -p ${workspaceFolder}" {
		t.Fatalf("%s", b)
	}
	if st, _ := os.Stat(file); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", st.Mode())
	}
	out, code = captureStdout(t, func() int { return RunMCPCommand([]string{"install", "cursor"}) })
	if code != 0 || !strings.Contains(out, "already") {
		t.Fatalf("second install: %d %s", code, out)
	}
	if code := RunMCPCommand([]string{"install", "nope"}); code != 1 {
		t.Fatal("an unknown agent was accepted")
	}
}

func TestWriteCodexServerPreservesSubtableAndComments(t *testing.T) {
	doc := "[mcp_servers.orbit] # managed\ncommand = \"/opt/[odd]/orbit\"\nargs = [\"old\"]\n\n[mcp_servers.orbit.env]\ncommand = \"keep-me\"\nargs = [\"keep\"]\n"
	out, _ := writeCodexServer([]byte(doc), "orbit")
	s := string(out)
	if !strings.Contains(s, "[mcp_servers.orbit.env]\ncommand = \"keep-me\"\nargs = [\"keep\"]\n") {
		t.Fatalf("subtable was corrupted:\n%s", s)
	}
	if strings.Count(s, "[mcp_servers.orbit]") != 1 {
		t.Fatalf("expected single orbit table header:\n%s", s)
	}
	if !strings.Contains(s, "command = \"orbit\"\nargs = [\"mcp\"]\n") {
		t.Fatalf("missing updated command/args:\n%s", s)
	}
}

func TestWriteFileKeepingModePreservesSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges on Windows")
	}
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	link := filepath.Join(dir, "link.json")
	if err := os.WriteFile(real, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := writeFileKeepingMode(link, []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink was replaced with a regular file")
	}
	got, err := os.ReadFile(real)
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("real target content = %q, %v", got, err)
	}
}
