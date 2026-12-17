// Package tasks builds the command line of a task (`orbit run`, the palette); running it is up to the caller, which
// owns the terminal.
package tasks

import (
	"fmt"
	"strings"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/platform"
)

// Spec is what to run for a task.
type Spec struct {
	Argv []string
	// Verbatim: Windows must get the arguments untouched (see platform.ShellCommand)
	Verbatim bool
	Cwd      string
	Env      map[string]string
	// Title is the command line, as the user would read it
	Title string
}

// Command is the shell command of the task with args appended, in its cwd and with its environment: env_file
// entries first, then the inline env on top.
func Command(t *config.TaskConfig, args []string) (Spec, error) {
	env, err := config.ReadEnvFiles(t.EnvFiles)
	if err != nil {
		return Spec{}, err
	}
	for k, v := range t.Env {
		env[k] = v
	}
	env["ORBIT_TASK"] = t.Name
	if t.PositionalArgs {
		return positional(t, args, env, platform.IsWindows)
	}
	line := t.Cmd
	if len(args) > 0 {
		line += " " + platform.QuoteArgs(args, t.Shell, platform.IsWindows)
	}
	argv, verbatim := platform.ShellCommand(line, t.Shell, platform.IsWindows)
	return Spec{Argv: argv, Verbatim: verbatim, Cwd: t.Cwd, Env: env, Title: strings.TrimSpace(line)}, nil
}

// positional runs the script of a task with `args: positional` as `sh -c <cmd> <task> <args…>`: the arguments are
// $1, $2… ($@) in it, and the task's name is $0, so the shell's own errors name it.
func positional(t *config.TaskConfig, args []string, env map[string]string, win bool) (Spec, error) {
	if !platform.PosixShell(t.Shell, win) {
		return Spec{}, fmt.Errorf("task %s: `args: positional` needs a POSIX shell (sh, bash, zsh…): set `shell:` on it", t.Name)
	}
	argv := append(platform.ShellArgv(t.Cmd, t.Shell, win), t.Name)
	argv = append(argv, args...)
	title := strings.TrimSpace(t.Cmd)
	if len(args) > 0 {
		title += " — " + platform.QuoteArgs(args, t.Shell, false)
	}
	return Spec{Argv: argv, Cwd: t.Cwd, Env: env, Title: title}, nil
}
