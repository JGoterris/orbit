# AI agents

Coding agents (Claude Code, Codex, Cursor, OpenCode…) can drive orbit: start the services they need, restart one
and check it came back healthy. They can also read the logs directly, so when something fails they get the error
output themselves and can debug it without you pasting anything. They talk to the same daemon as the TUI, so
whatever an agent does shows up in your orbit window.

There are two ways to give an agent orbit, and nothing sets up either for you:

- **The MCP server** (`orbit mcp`): orbit's own tools in the agent, with nothing for it to learn. The simplest
  choice for an agent that speaks [MCP](https://modelcontextprotocol.io), which most do.
- **The [Agent Skill](https://github.com/JGoterris/orbit/tree/main/skills/orbit)**: it teaches the agent to use the
  CLI without blocking on commands that never return (`orbit up`, `orbit logs -f`, the TUI). For agents without
  MCP, or alongside the server for what its tools do not cover.

## The MCP server

`orbit mcp` serves the project of the folder it starts in over the Model Context Protocol, on stdin/stdout. Add it
to your agent once and it works in every project:

```bash
orbit mcp install claude     # Claude Code (through `claude mcp add --scope user`)
orbit mcp install codex      # ~/.codex/config.toml
orbit mcp install gemini     # ~/.gemini/settings.json
orbit mcp install cursor     # ~/.cursor/mcp.json
orbit mcp install vscode     # VS Code's user mcp.json (Copilot)
orbit mcp install opencode   # ~/.config/opencode/opencode.json
```

`install` adds an `orbit` entry and leaves the rest of the file as it was; run it again to point the entry at
another orbit binary. Then restart the agent. For any other agent, the server is the command `orbit mcp`; an
agent that does not start its servers in the project folder can name it with `orbit mcp -p <path>` (Cursor and VS
Code get `-p ${workspaceFolder}`, which they fill in).

The tools:

| Tool | What it does |
| --- | --- |
| `overview` | the project: services (type, port and named ports, url, dependencies, autostart, status), groups, tasks and profiles |
| `status` | the state of every service, with pid, uptime, health, last error and memory |
| `logs` | recent output of some services or all, oldest first; `grep` searches further back |
| `start` | starts services or groups (none: the autostart ones) and waits until they are ready; starts orbit in the background if it is not running |
| `stop` | stops services or groups, and what depends on them (none: everything) |
| `restart` | restarts services or groups and waits until they are ready; what was not running is started |
| `run_task` | runs a task of `orbit.yaml` to completion (after starting the services it needs) and returns its exit code and output; `timeoutSeconds` (default 600) |
| `reload` | applies the edits made to `orbit.yaml` to the running orbit, and says what changed |

Every tool takes an optional `project` (a name or a path, as `-p`) to act on another project than the agent's.
`overview`, `status` and `logs` only read; the client can let the agent use them without asking you each time.
A task runs without a terminal: what would prompt for input fails instead of waiting.

The server also tells the agent the same rules as the skill: the stack is yours, so it does not stop or restart
what it was not asked to touch, and it does not change your profiles or plugins.

### Agents in git worktrees

An agent that works in its own [git worktree](configuration.md#git-worktrees), as most agents can, gets that
worktree's own orbit: its `start` runs a copy of the stack next to yours, with
its own containers and volumes, and never touches the services of your main worktree. For the copy to also get its
own ports, give the services `port: auto`, or put the `auto` ports in a profile listed in `worktrees.profiles`: it is
active from the first start, even when the agent is the one that starts it. `overview` tells the agent which ports
its copy got.

## The skill

The skill is for agents without MCP, and goes well with the server too: an agent that has orbit's tools uses them,
and the skill adds the commands they do not cover (`orbit validate`, `orbit console <svc> -- cmd`, `orbit env`,
`orbit graph`).

### Install the skill

With the [`skills`](https://skills.sh) CLI, for any supported agent:

```bash
npx skills add JGoterris/orbit --skill orbit              # this project
npx skills add JGoterris/orbit --skill orbit -g           # every project
npx skills add JGoterris/orbit --skill orbit -a claude-code
```

As a Claude Code plugin:

```text
/plugin marketplace add JGoterris/orbit
/plugin install orbit@orbit
```

Or copy [`skills/orbit`](https://github.com/JGoterris/orbit/tree/main/skills/orbit) into your agent's skills folder
(`~/.claude/skills/` for Claude Code).

### The commands it relies on

They are plain CLI commands, so they are just as handy in your own scripts:

| Command | What it is for |
| --- | --- |
| `orbit status --json` | state of every service; `"running": false` (exit code 1) when nothing runs |
| `orbit up -d [svc…]` | starts the services in the background daemon and returns once they are ready (exit code 1 if not) |
| `orbit ctl restart <svc…>` | restarts and waits until ready; with nothing running it starts the daemon first |
| `orbit logs <svc…> -n 100 --json` | recent logs, one `{"service","stream","text"}` object per line |
| `orbit logs <svc…> --grep <re>` | only the matching lines |
| `orbit validate` / `orbit ctl reload` | check and apply edits to `orbit.yaml` |
| `orbit run [task] [-- args]` | list or run a task |
| `orbit graph` | dependency graph |

The skill needs orbit 1.4 or later (`up -d`, `logs --json`, and `ctl` starting the daemon).
