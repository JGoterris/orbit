package cli

import (
	"fmt"
	"os"
	"slices"
)

// Subcommands are the words that select a command; anything else in first position is the TUI's directory.
var Subcommands = []string{"up", "down", "logs", "graph", "ls", "init", "validate", "open", "projects", "status", "ctl", "daemon", "run", "update", "plugin", "console", "env", "browse", "mcp", "worktree"}

// Invocation is a parsed command line: which command, its arguments and the directory it works on.
type Invocation struct {
	Options Options
	// Sub is empty for the TUI.
	Sub string
	// Rest are the positionals after the subcommand (service names, ctl action...).
	Rest []string
	// Args are what follows `--` in `orbit run <task> -- args` (or `orbit console <svc> -- command`): they go to the
	// task or the command, not to orbit.
	Args []string
	// Dir is the directory given on the command line, "" when there is none.
	Dir string
}

// UsageError is a mistake in the command line; the caller prints it with a pointer to --help.
type UsageError struct{ Msg string }

func (e *UsageError) Error() string { return e.Msg }

func usagef(format string, a ...any) error { return &UsageError{Msg: fmt.Sprintf(format, a...)} }

// Parse turns os.Args[1:] into an Invocation, applying the same positional rules as the TS version.
func Parse(args []string) (Invocation, error) {
	opts, pos, tail, err := parseArgsSplit(args)
	if err != nil {
		return Invocation{}, &UsageError{Msg: err.Error()}
	}
	inv := Invocation{Options: opts}
	if len(pos) > 0 && (pos[0] == "run" || pos[0] == "console") {
		inv.Args = tail
	} else {
		pos = append(pos, tail...)
	}
	if opts.Help || opts.Version {
		return inv, nil
	}
	var rest []string
	if len(pos) > 0 {
		command := pos[0]
		rest = pos[1:]
		if slices.Contains(Subcommands, command) {
			inv.Sub, inv.Rest = command, rest
		} else {
			// `orbit <dir>`: the TUI for that directory
			inv.Dir, inv.Rest = command, rest
		}
	}

	maxExtra := 0
	switch inv.Sub {
	case "up", "logs", "ctl", "plugin":
		maxExtra = -1 // any number
	case "init", "open", "daemon", "validate", "run", "console", "env", "browse":
		maxExtra = 1
	case "mcp":
		maxExtra = 2 // install <agent>
	case "worktree":
		maxExtra = 2 // add|rm <name>
	}
	if inv.Sub == "open" && len(rest) != 1 {
		return inv, usagef("usage: orbit open <project name or path>")
	}
	switch {
	case inv.Sub == "console" && len(rest) == 0:
		return inv, usagef("usage: orbit console <service> [-- command…]")
	case inv.Sub == "env" && len(rest) == 0:
		return inv, usagef("usage: orbit env <service> [--reveal] [--json]")
	case inv.Sub == "browse" && len(rest) == 0:
		return inv, usagef("usage: orbit browse <service>")
	}
	if opts.Reveal && inv.Sub != "env" {
		return inv, usagef("--reveal works with `orbit env`")
	}
	if inv.Sub == "worktree" && len(rest) == 0 {
		return inv, usagef("usage: orbit worktree add <name> [--branch <branch>] [--path <path>] | ls | rm <name> [--force] | sync")
	}
	if (opts.Branch != "" || opts.Path != "") && (inv.Sub != "worktree" || len(rest) == 0 || rest[0] != "add") {
		return inv, usagef("--branch and --path work with `orbit worktree add`")
	}
	if maxExtra >= 0 && len(inv.Rest) > maxExtra {
		return inv, usagef("unexpected argument %q", inv.Rest[maxExtra])
	}
	switch inv.Sub {
	case "init", "daemon", "validate":
		if len(inv.Rest) > 0 {
			inv.Dir = inv.Rest[0]
		}
	}
	if opts.Project != "" {
		switch {
		case !slices.Contains([]string{"up", "down", "status", "ctl", "logs", "run", "ls", "graph", "console", "env", "browse", "mcp"}, inv.Sub):
			return inv, usagef("-p/--project works with up, down, status, ctl, logs, run, ls, graph, console, env, browse and mcp")
		case opts.Config != "":
			return inv, usagef("-p/--project and -c/--config cannot be combined")
		}
	}
	if opts.All && inv.Sub != "down" {
		return inv, usagef("--all works with `orbit down`")
	}
	if opts.All && opts.Project != "" {
		return inv, usagef("--all and -p/--project cannot be combined")
	}
	if inv.Dir != "" && inv.Sub != "init" && inv.Sub != "open" {
		if st, err := os.Stat(inv.Dir); err != nil || !st.IsDir() {
			return inv, usagef("unknown command or directory %q", inv.Dir)
		}
	}
	return inv, nil
}
