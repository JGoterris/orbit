//go:build windows

package console

import (
	"context"
	"strings"
	"sync"
	"syscall"

	"github.com/UserExistsError/conpty"
	"golang.org/x/sys/windows"

	"github.com/JGoterris/orbit/internal/platform"
)

type winPTY struct {
	c      *conpty.ConPty
	mu     sync.Mutex
	closed bool
}

func ptySupported() bool { return conpty.IsConPtyAvailable() }

func startPTY(argv []string, verbatim bool, dir string, env []string, cols, rows int) (ptyProcess, error) {
	cmdLine := windows.ComposeCommandLine(argv)
	if verbatim && len(argv) > 0 {
		first := argv[0]
		if strings.ContainsAny(first, " \t") && !strings.HasPrefix(first, `"`) {
			first = `"` + first + `"`
		}
		if len(argv) == 1 {
			cmdLine = first
		} else {
			cmdLine = first + " " + strings.Join(argv[1:], " ")
		}
	}
	c, err := conpty.Start(cmdLine,
		conpty.ConPtyDimensions(cols, rows), conpty.ConPtyWorkDir(dir), conpty.ConPtyEnv(env))
	if err != nil {
		return nil, err
	}
	return &winPTY{c: c}, nil
}

func (p *winPTY) Read(b []byte) (int, error) { return p.c.Read(b) }
func (p *winPTY) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, syscall.EINVAL
	}
	return p.c.Write(b)
}
func (p *winPTY) Pid() int { return p.c.Pid() }
func (p *winPTY) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	return p.c.Close()
}

func (p *winPTY) Resize(cols, rows int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	return p.c.Resize(cols, rows)
}

func (p *winPTY) Wait() int {
	code, err := p.c.Wait(context.Background())
	if err != nil {
		return 1
	}
	return int(code)
}

func (p *winPTY) Signal(sig syscall.Signal) { platform.KillTree(p.Pid(), sig) }
