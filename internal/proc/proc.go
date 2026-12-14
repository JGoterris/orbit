// Package proc runs external commands and probes ports.
package proc

import (
	"bytes"
	"context"
	"net"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/JGoterris/orbit/internal/platform"
)

// Result is the outcome of a command that ran to completion.
type Result struct {
	Code   int
	Stdout string
	Stderr string
}

// Options tune Exec; the zero value runs with orbit's own environment and a closed stdin.
type Options struct {
	Dir string
	// Env replaces the environment when non-nil (KEY=value entries)
	Env []string
	// Timeout kills the command when it takes longer; 0 means no limit
	Timeout time.Duration
	// Input is written to the command's stdin; nil closes it
	Input *string
	// Detached runs it in a new session, without a controlling terminal: ssh/gpg cannot prompt over the TUI, they fail instead
	Detached bool
	// Verbatim (Windows): do not quote or escape the arguments (see platform.ShellCommand)
	Verbatim bool
}

// Exec runs a command to completion and captures its output. It never fails for a non-zero exit: a command that
// cannot even start gets code 127 and the reason in Stderr.
func Exec(argv []string, opts Options) Result {
	return ExecContext(context.Background(), argv, opts)
}

func ExecContext(ctx context.Context, argv []string, opts Options) Result {
	if len(argv) == 0 {
		return Result{Code: 127, Stderr: "empty command"}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = opts.Dir
	cmd.Env = opts.Env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if opts.Input != nil {
		cmd.Stdin = strings.NewReader(*opts.Input)
	}
	if opts.Detached {
		platform.SetDetached(cmd)
	}
	if opts.Verbatim {
		platform.SetVerbatimArgs(cmd, argv)
	}
	if opts.Timeout > 0 {
		// a grandchild that outlives the command (the `sleep` of `sh -c "sleep 30"`) keeps the pipes open: do not wait for it
		cmd.WaitDelay = 2 * time.Second
	}
	if err := cmd.Start(); err != nil {
		return Result{Code: 127, Stderr: err.Error()}
	}
	kill := func() {
		if opts.Detached && platform.KillTree(cmd.Process.Pid, syscall.SIGKILL) {
			return
		}
		cmd.Process.Kill()
	}
	done := make(chan struct{})
	defer close(done)
	var timeout <-chan time.Time
	if opts.Timeout > 0 {
		t := time.NewTimer(opts.Timeout)
		defer t.Stop()
		timeout = t.C
	}
	go func() {
		select {
		case <-done:
		case <-timeout:
			kill()
		case <-ctx.Done():
			kill()
		}
	}()
	err := cmd.Wait()
	code := 0
	switch {
	case cmd.ProcessState != nil:
		code = cmd.ProcessState.ExitCode()
		if code == -1 { // killed by a signal
			code = 128
			if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = 128 + int(ws.Signal())
			}
		}
	case err != nil:
		code = 127
		stderr.WriteString(err.Error())
	}
	return Result{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

// IsPortOpen reports whether something accepts connections on host:port.
// When host is empty, both 127.0.0.1 and ::1 are probed.
func IsPortOpen(port int, host string, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = 800 * time.Millisecond
	}
	hosts := []string{host}
	if host == "" {
		hosts = []string{"127.0.0.1", "::1"}
	}
	for _, h := range hosts {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(h, strconv.Itoa(port)), timeout)
		if err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

// validateOpenURL accepts only well-formed http/https URLs without control characters or quotes.
func validateOpenURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f || r == '"' {
			return "", false
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return u.String(), true
	default:
		return "", false
	}
}

// OpenURL opens an http(s) URL in the host browser.
func OpenURL(rawURL string) bool {
	safe, ok := validateOpenURL(rawURL)
	if !ok {
		return false
	}
	winOpen := []string{"rundll32.exe", "url.dll,FileProtocolHandler", safe}
	var candidates [][]string
	switch runtime.GOOS {
	case "darwin":
		candidates = [][]string{{"open", "--", safe}}
	case "windows":
		candidates = [][]string{winOpen}
	default:
		candidates = [][]string{{"xdg-open", safe}, {"wslview", safe}, winOpen}
	}
	for _, argv := range candidates {
		if _, err := exec.LookPath(argv[0]); err != nil {
			continue
		}
		if Exec(argv, Options{Timeout: 5 * time.Second}).Code == 0 {
			return true
		}
	}
	return false
}

// Which is the path of a program on PATH, or "".
func Which(name string) string {
	p, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return p
}

// EnvList turns a map into KEY=value entries on top of orbit's own environment (extra wins).
// On Windows, environment variable names are deduplicated case-insensitively (e.g. Path vs PATH).
func EnvList(extra map[string]string) []string {
	return mergeEnv(os.Environ(), extra, runtime.GOOS == "windows")
}

func mergeEnv(base []string, extra map[string]string, caseInsensitive bool) []string {
	type entry struct {
		key string
		val string
	}
	norm := func(k string) string {
		if caseInsensitive {
			return strings.ToUpper(k)
		}
		return k
	}
	merged := map[string]entry{}
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok {
			merged[norm(k)] = entry{key: k, val: v}
		}
	}
	for k, v := range extra {
		merged[norm(k)] = entry{key: k, val: v}
	}
	out := make([]string, 0, len(merged))
	for _, e := range merged {
		out = append(out, e.key+"="+e.val)
	}
	return out
}
