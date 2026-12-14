// Package health runs the checks that say whether a service is up.
package health

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/platform"
	"github.com/JGoterris/orbit/internal/proc"
)

// Result is the outcome of one check.
type Result struct {
	OK     bool
	Detail string
}

func ms(v int64) time.Duration { return time.Duration(v) * time.Millisecond }

func parseTCP(target string) (host string, port int) {
	if h, p, err := net.SplitHostPort(target); err == nil {
		if h == "" {
			h = "127.0.0.1"
		}
		portNum, _ := strconv.Atoi(p)
		return h, portNum
	}
	i := strings.LastIndex(target, ":")
	if i == -1 {
		p, _ := strconv.Atoi(target)
		return "127.0.0.1", p
	}
	host = strings.Trim(target[:i], "[]")
	if host == "" {
		host = "127.0.0.1"
	}
	p, _ := strconv.Atoi(target[i+1:])
	return host, p
}

// Describe is what the check does, in one line.
func Describe(h *config.HealthCheck) string { return h.Describe() }

// DescribeReadiness is everything a service must satisfy to be ready: its health check and/or its log pattern.
func DescribeReadiness(svc *config.ServiceConfig) string {
	var parts []string
	if svc.ReadyWhen != nil {
		parts = append(parts, fmt.Sprintf("log %q", svc.ReadyWhen.Log))
	}
	if svc.Health != nil {
		parts = append(parts, svc.Health.Describe())
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, " + ")
}

// Check runs the health check of a service once. containerID is the container the service runs in, if any.
func Check(h *config.HealthCheck, svc *config.ServiceConfig, containerID string) Result {
	return CheckContext(context.Background(), h, svc, svc.Env, containerID)
}

// CheckContext runs the health check with cancellation and an explicit env map (including env_file variables).
func CheckContext(ctx context.Context, h *config.HealthCheck, svc *config.ServiceConfig, env map[string]string, containerID string) Result {
	if env == nil && svc != nil {
		env = svc.Env
	}
	switch {
	case h.Http != "":
		client := &http.Client{
			Timeout:       ms(h.Timeout),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.Http, nil)
		if err != nil {
			return Result{Detail: err.Error()}
		}
		res, err := client.Do(req)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return Result{Detail: "timeout"}
			}
			if ue, ok := err.(interface{ Unwrap() error }); ok {
				if ne, ok := ue.Unwrap().(net.Error); ok && ne.Timeout() {
					return Result{Detail: "timeout"}
				}
			}
			return Result{Detail: err.Error()}
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64*1024))
		res.Body.Close()
		return Result{OK: res.StatusCode < 500, Detail: fmt.Sprintf("HTTP %d", res.StatusCode)}
	case h.Tcp != "":
		host, port := parseTCP(h.Tcp)
		ok := proc.IsPortOpen(port, host, ms(h.Timeout))
		if ok {
			return Result{OK: true, Detail: fmt.Sprintf("port %d open", port)}
		}
		return Result{Detail: fmt.Sprintf("port %d closed", port)}
	case h.Cmd != "":
		argv, verbatim := platform.ShellCommand(h.Cmd, svc.Shell, platform.IsWindows)
		res := proc.ExecContext(ctx, argv, proc.Options{
			Verbatim: verbatim, Detached: true, Dir: svc.Cwd, Env: proc.EnvList(env), Timeout: ms(h.Timeout),
		})
		return Result{OK: res.Code == 0, Detail: fmt.Sprintf("exit %d", res.Code)}
	case h.Container:
		if containerID == "" {
			return Result{Detail: "no container"}
		}
		res := proc.ExecContext(ctx, []string{"docker", "inspect", "-f",
			"{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}", containerID},
			proc.Options{Timeout: ms(h.Timeout)})
		status := strings.TrimSpace(res.Stdout)
		detail := status
		if detail == "" {
			detail = "unknown"
		}
		return Result{OK: status == "healthy" || status == "running", Detail: detail}
	}
	return Result{OK: true}
}
