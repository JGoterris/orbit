package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// `orbit mcp install <agent>` adds orbit to the MCP servers of an AI agent, for every project: the server acts on
// the folder the agent works in. Claude Code and Codex start their servers in it; the editors are given it as
// ${workspaceFolder}, which they fill in.

type mcpAgent struct {
	name, title string
	// file is the config file the server goes in ("" for claude, which has its own command for it)
	file func() (string, error)
	// write adds (or updates) the server in the content of file and returns the new content
	write func(content []byte, command string) ([]byte, error)
}

func homeFile(parts ...string) func() (string, error) {
	return func() (string, error) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(append([]string{home}, parts...)...), nil
	}
}

// workspaceArgs are the arguments for an editor, whose servers do not start in the project: it fills in the folder.
var workspaceArgs = []string{"mcp", "-p", "${workspaceFolder}"}

var mcpAgents = []mcpAgent{
	{name: "claude", title: "Claude Code"},
	{name: "codex", title: "Codex", file: func() (string, error) {
		if home := os.Getenv("CODEX_HOME"); home != "" {
			return filepath.Join(home, "config.toml"), nil
		}
		return homeFile(".codex", "config.toml")()
	}, write: writeCodexServer},
	{name: "gemini", title: "Gemini CLI", file: homeFile(".gemini", "settings.json"),
		write: func(b []byte, command string) ([]byte, error) {
			return setJSONEntry(b, "mcpServers", "orbit", map[string]any{"command": command, "args": []string{"mcp"}})
		}},
	{name: "cursor", title: "Cursor", file: homeFile(".cursor", "mcp.json"),
		write: func(b []byte, command string) ([]byte, error) {
			return setJSONEntry(b, "mcpServers", "orbit", map[string]any{"command": command, "args": workspaceArgs})
		}},
	{name: "vscode", title: "VS Code (Copilot)", file: func() (string, error) {
		dir, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(dir, "Code", "User", "mcp.json"), nil
	}, write: func(b []byte, command string) ([]byte, error) {
		return setJSONEntry(b, "servers", "orbit", map[string]any{"type": "stdio", "command": command, "args": workspaceArgs})
	}},
	{name: "opencode", title: "opencode", file: func() (string, error) {
		if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
			return filepath.Join(dir, "opencode", "opencode.json"), nil
		}
		return homeFile(".config", "opencode", "opencode.json")()
	}, write: func(b []byte, command string) ([]byte, error) {
		return setJSONEntry(b, "mcp", "orbit", map[string]any{"type": "local", "command": []string{command, "mcp"}, "enabled": true})
	}},
}

func mcpAgentNames() string {
	names := make([]string, len(mcpAgents))
	for i, a := range mcpAgents {
		names[i] = a.name
	}
	return strings.Join(names, ", ")
}

// orbitCommand is how an agent should start orbit: plain `orbit` when that is this very binary on the PATH (it
// survives upgrades), else its absolute path.
func orbitCommand() string {
	exe, err := os.Executable()
	if err != nil {
		return "orbit"
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if onPath, err := exec.LookPath("orbit"); err == nil {
		if resolved, err := filepath.EvalSymlinks(onPath); err == nil {
			if a, errA := os.Stat(resolved); errA == nil {
				if b, errB := os.Stat(exe); errB == nil && os.SameFile(a, b) {
					return "orbit"
				}
			}
		}
	}
	return exe
}

// RunMCPCommand is `orbit mcp install <agent>`, the only subcommand of `orbit mcp`.
func RunMCPCommand(args []string) int {
	if len(args) == 0 || args[0] != "install" || len(args) > 2 {
		errorln("usage: orbit mcp (serve the project to an AI agent on stdin/stdout) or orbit mcp install <agent>")
		return 1
	}
	if len(args) == 1 {
		errorln("usage: orbit mcp install <agent>   (agents: " + mcpAgentNames() + ")")
		return 1
	}
	i := slices.IndexFunc(mcpAgents, func(a mcpAgent) bool { return a.name == strings.ToLower(args[1]) })
	if i < 0 {
		errorln(fmt.Sprintf("unknown agent %q (agents: %s)", args[1], mcpAgentNames()))
		return 1
	}
	agent, command := mcpAgents[i], orbitCommand()
	if agent.name == "claude" {
		return installClaude(command)
	}
	file, err := agent.file()
	if err != nil {
		errorln(err.Error())
		return 1
	}
	before, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errorln(err.Error())
		return 1
	}
	after, err := agent.write(before, command)
	if err != nil {
		errorln(fmt.Sprintf("%s: %v", file, err))
		fmt.Fprintln(os.Stderr, "add orbit to it by hand: the command is `"+command+" mcp`")
		return 1
	}
	if bytes.Equal(before, after) {
		fmt.Println(dim(fmt.Sprintf("orbit is already an MCP server of %s (%s)", agent.title, file)))
		return 0
	}
	if err := writeFileKeepingMode(file, after); err != nil {
		errorln(err.Error())
		return 1
	}
	fmt.Println(green(fmt.Sprintf("orbit added to the MCP servers of %s", agent.title)) + dim(" ("+file+")"))
	fmt.Println(dim("restart " + agent.title + " (or reload its MCP servers) to use it"))
	return 0
}

// installClaude goes through `claude mcp add`, which owns the file Claude Code keeps its servers in.
func installClaude(command string) int {
	if _, err := exec.LookPath("claude"); err != nil {
		errorln("the claude command is not on the PATH; once it is, run: claude mcp add --scope user orbit -- " + command + " mcp")
		return 1
	}
	add := func() ([]byte, error) {
		return exec.Command("claude", "mcp", "add", "--scope", "user", "orbit", "--", command, "mcp").CombinedOutput()
	}
	out, err := add()
	if err != nil && strings.Contains(string(out), "already exists") {
		// replace it, in case it points to another orbit
		if rm, rmErr := exec.Command("claude", "mcp", "remove", "--scope", "user", "orbit").CombinedOutput(); rmErr != nil {
			errorln(strings.TrimSpace(string(out)))
			fmt.Fprintln(os.Stderr, strings.TrimSpace(string(rm)))
			return 1
		}
		out, err = add()
	}
	if err != nil {
		errorln("claude mcp add: " + strings.TrimSpace(string(out)))
		return 1
	}
	fmt.Println(green("orbit added to the MCP servers of Claude Code") + dim(" (user scope: every project)"))
	fmt.Println(dim("start a new Claude Code session to use it"))
	return 0
}

func writeFileKeepingMode(file string, content []byte) error {
	target := file
	if resolved, err := filepath.EvalSymlinks(file); err == nil {
		target = resolved
	}
	mode := fs.FileMode(0o600)
	if st, err := os.Stat(target); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

// ------------------------------------------------------------------ JSON

// orderedObject is a JSON object that keeps the order of its keys, so that rewriting a config file only changes
// the entry orbit adds.
type orderedObject []orderedField

type orderedField struct {
	key   string
	value json.RawMessage
}

func parseObject(b []byte) (orderedObject, error) {
	if len(bytes.TrimSpace(b)) == 0 {
		return orderedObject{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not a JSON object (comments are not supported)")
	}
	var obj orderedObject
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("invalid JSON (comments are not supported): %v", err)
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, fmt.Errorf("invalid JSON (comments are not supported): %v", err)
		}
		obj = append(obj, orderedField{tok.(string), value})
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("invalid JSON: %v", err)
	}
	if _, err := dec.Token(); err == nil {
		return nil, errors.New("invalid JSON: something follows the object")
	}
	return obj, nil
}

func (o orderedObject) get(key string) (json.RawMessage, bool) {
	for _, f := range o {
		if f.key == key {
			return f.value, true
		}
	}
	return nil, false
}

func (o orderedObject) set(key string, value json.RawMessage) orderedObject {
	for i, f := range o {
		if f.key == key {
			o[i].value = value
			return o
		}
	}
	return append(o, orderedField{key, value})
}

func (o orderedObject) marshal() []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(f.key)
		b.Write(k)
		b.WriteByte(':')
		b.Write(f.value)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// setJSONEntry sets doc[section][name] = value, keeping everything else. The content comes back unchanged when the
// entry is already there as it should be.
func setJSONEntry(doc []byte, section, name string, value any) ([]byte, error) {
	top, err := parseObject(doc)
	if err != nil {
		return nil, err
	}
	var inner orderedObject
	if raw, ok := top.get(section); ok && string(bytes.TrimSpace(raw)) != "null" {
		if inner, err = parseObject(raw); err != nil {
			return nil, fmt.Errorf("%q: %v", section, err)
		}
	}
	want, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if raw, ok := inner.get(name); ok {
		var a, b bytes.Buffer
		if json.Compact(&a, raw) == nil && json.Compact(&b, want) == nil && bytes.Equal(a.Bytes(), b.Bytes()) {
			return doc, nil
		}
	}
	top = top.set(section, inner.set(name, want).marshal())
	var out bytes.Buffer
	if err := json.Indent(&out, top.marshal(), "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

// ------------------------------------------------------------------ TOML (Codex)

// tomlTableHeader extracts the table name from a TOML header line (ignoring inline comments), e.g.
// `[mcp_servers.orbit] # comment` → `mcp_servers.orbit`.
func tomlTableHeader(line string) (string, bool) {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "[") || strings.HasPrefix(t, "[[") {
		return "", false
	}
	closeIdx := strings.IndexByte(t, ']')
	if closeIdx <= 1 {
		return "", false
	}
	rest := strings.TrimSpace(t[closeIdx+1:])
	if rest != "" && !strings.HasPrefix(rest, "#") {
		return "", false
	}
	return strings.TrimSpace(t[1:closeIdx]), true
}

// writeCodexServer sets the [mcp_servers.orbit] table of Codex's config.toml, replacing command and args while
// preserving other keys and subtables (such as [mcp_servers.orbit.env]).
func writeCodexServer(doc []byte, command string) ([]byte, error) {
	table := "[mcp_servers.orbit]\ncommand = " + strconv.Quote(command) + "\nargs = [\"mcp\"]\n"
	lines := strings.SplitAfter(string(doc), "\n")
	start, end := -1, len(lines)
	for i, l := range lines {
		hdr, isHdr := tomlTableHeader(l)
		if start < 0 {
			if isHdr && hdr == "mcp_servers.orbit" {
				start = i
			}
			continue
		}
		// stop at the next table header (including subtables like [mcp_servers.orbit.env], which must be kept untouched)
		if isHdr || strings.HasPrefix(strings.TrimSpace(l), "[[") {
			end = i
			break
		}
	}
	if start < 0 {
		text := string(doc)
		switch {
		case text == "":
		case strings.HasSuffix(text, "\n\n"):
		case strings.HasSuffix(text, "\n"):
			text += "\n"
		default:
			text += "\n\n"
		}
		return []byte(text + table), nil
	}
	// keep what [mcp_servers.orbit] itself had beyond command and args (timeouts, enabled…)
	var kept []string
	inArray := false // continuation lines of a multiline `args = [`
	for _, l := range lines[start+1 : end] {
		if inArray {
			inArray = !strings.Contains(l, "]")
			continue
		}
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "#") {
			kept = append(kept, l)
			continue
		}
		key, value, hasEq := strings.Cut(l, "=")
		key = strings.TrimSpace(key)
		if !hasEq || (key != "command" && key != "args") {
			kept = append(kept, l)
			continue
		}
		if key == "args" {
			val := strings.TrimSpace(value)
			if strings.HasPrefix(val, "[") && !strings.Contains(val, "]") {
				inArray = true
			}
		}
	}
	body := table + strings.Join(kept, "")
	if end < len(lines) && !strings.HasSuffix(body, "\n\n") {
		body = strings.TrimRight(body, "\n") + "\n\n"
	}
	out := strings.Join(lines[:start], "") + body + strings.Join(lines[end:], "")
	if out == string(doc) {
		return doc, nil
	}
	return []byte(out), nil
}
