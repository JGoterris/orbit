# Configuration (`orbit.yaml`)

A full example with every option. Services defined in a `docker-compose.yml` are imported automatically; in
`orbit.yaml` you only override what you need.

```yaml
name: my-stack
compose: ./docker-compose.yml   # optional; by default the compose in this directory is imported. false = don't import
env:                            # variables for all services. ${VAR} and ${VAR:-def} are interpolated (+ .env)
  LOG_LEVEL: info
env_file: .env.shared           # .env files for all services (optional)
shell: pwsh                     # optional: shell for cmd, hooks, health and console (default: sh, or cmd.exe on Windows)

services:
  api:                          # type: process (default if there is a cmd)
    cmd: bun run dev
    cwd: ./api
    env: { PORT: "3000" }
    env_file:                   # path, list of paths, or { path, required: false } if optional
      - ./api/.env
      - { path: ./api/.env.local, required: false }
    port: 3000                  # checks for occupied port, TCP health by default, `o` key (`auto`: orbit picks one)
    depends_on: [postgres, redis]
    health: { http: "http://localhost:3000/health", interval: 2s, timeout: 2s }
    ready_when: { log: "Listening on" }   # not ready until a stdout/stderr line matches ("/regex/i" also works)
    restart: on-failure         # no | on-failure | always
    watch: ["src/**", "package.json"]   # restart on change; globs relative to `cwd`
    # long form:
    # watch:
    #   paths: ["**/*.go", "go.mod"]
    #   ignore: ["**/*_test.go"]   # .git, node_modules and editor swap files are always ignored
    #   debounce: 1s               # quiet time needed after the last change (default 1s)
    #   cooldown: 10s              # at most one restart per cooldown; changes in between are batched (default 10s)
    shell: bash                 # optional, overrides the global one for this service
    console: bin/rails console  # `i` opens it in a terminal (process: in cwd/env; docker: inside the container)
    start_timeout: 60s
    stop_timeout: 8s

  redis:                        # type: docker (if there is an image)
    image: redis:7-alpine
    ports: ["6379:6379"]
    volumes: ["./data:/data"]
    cmd: redis-server --appendonly yes
    console: redis-cli          # `docker exec -it`; without `console:` you get bash/sh

  auth0:                        # type: external — orbit does not run it, only health-checks it
    type: external
    health: "https://my-tenant.eu.auth0.com/.well-known/openid-configuration"
    url: https://manage.auth0.com   # `o` opens it
  managed-db:
    type: external
    health: "tcp:db.example.com:5432"
    console: psql "$DATABASE_URL"   # `i` opens it on the host (with the service's env / env_file)

  postgres:                     # defined in docker-compose.yml: only fields overridden here
    restart: always

  docs:
    cmd: bun run docs
    autostart: false            # not started with S / --up

  worker:
    cmd: bun run worker
    mem_limit: 1G               # alert (orange ≥85 %, red ≥100 %); 512m, 1.5G, or bytes
    leak_detection: false       # default true: warn about sustained memory growth

  build-lib:                    # one-off step of the startup: build, provisioning…
    cmd: mvn -q install -pl shared-kernel -am -DskipTests
    oneshot: true               # "ready" when it finishes with exit code 0; its dependents wait

  seeded-api:
    cmd: bun run dev
    pre_start: "rm -rf tmp/*"   # before launching; if it fails the service is `failed`
    post_start:                 # once ready; a failure is only reported
      - ./scripts/check-seed.sh
      - { cmd: "curl -fsS localhost:3000/warmup", timeout: 10s }
    post_stop: "echo cleaned"   # after it goes down, however it went down

groups:
  backend: [postgres, redis, api]

default_profiles: [light]       # optional: the profiles that apply when nothing else selects them
profiles:                       # optional sets of changes, laid over this file: --profile debug, or `p` in the TUI
  debug:
    description: verbose logs and tracing
    services:
      api: { env: { LOG_LEVEL: debug } }              # change a service
      tracing: { image: jaegertracing/all-in-one }    # add one that only exists with this profile
  light:
    services:
      worker: null                                    # null removes a service

tasks:                          # commands on demand: `orbit run <task>` and the command palette
  lint: golangci-lint run
  migrate:
    cmd: npm run migrate
    description: Apply DB migrations
    cwd: ./api
    env: { LOG_LEVEL: debug }
    depends_on: [postgres]      # started (and waited for) before the task runs
```

## Profiles

A profile is a set of changes that apply on top of `orbit.yaml` while it is active: it can add services, change the
ones that exist, or remove them. Use them for the optional parts of a stack (tracing, mocks, a heavy worker) and for
settings that only make sense in some situations.

```yaml
services:
  api: { cmd: bun dev, depends_on: [postgres] }
  worker: { cmd: bun worker }

profiles:
  debug:
    description: verbose logs and tracing      # shown in the picker
    services:
      api: { env: { LOG_LEVEL: debug } }        # merged into the api service
      tracing: { image: jaegertracing/all-in-one }
  light:
    services:
      worker: null                              # not part of the project while `light` is active
```

A profile can set `description`, `env`, `env_file`, `shell`, `services`, `groups` and `tasks`: the same merge as
[`orbit.local.yaml`](#local-overrides-orbitlocalyaml) (mappings merge, lists and values replace, `null` removes). It
can also remove a service imported from a compose file. It cannot change `name` or `compose`, which identify the
project. Order of application: `orbit.yaml`, then the active profiles in the order they were given, then
`orbit.local.yaml`, which always wins.

```bash
orbit --profile debug            # also: orbit up --profile debug,light · --profile a --profile b
orbit --no-profiles              # none, whatever was saved or set as a default
ORBIT_PROFILES=debug orbit       # the same as the flag, but not remembered
orbit ls                         # lists them: profiles (* active): debug*, light
orbit ctl reload --profile light # changes the profiles of an orbit that is already running
```

Which ones are active, first match wins: `--profile` / `--no-profiles`, `ORBIT_PROFILES`, the selection saved for the
project, `default_profiles` (plus, in a linked git worktree, [`worktrees.profiles`](#git-worktrees)). A `--profile` given to `orbit`, `up` or `ctl` (and a change made in the TUI) is **remembered for the project**, so
the next `orbit` opens with the same ones; use `--no-profiles` to clear it. Commands that only look (`ls`, `graph`,
`validate`…) use the flag without saving it. A name that does not exist
is an error (with a suggestion), except in the saved selection: a profile you deleted since is just ignored.

In the TUI, `p` opens the profile picker (`space` toggles, `enter` shows what would change, `y` applies it): only the
services that differ are started, stopped or restarted, as with any other `orbit.yaml` edit. The active ones show in
the header (`⚑ debug`). `orbit validate` checks every profile, active or not.

When a profile removes a service:

- it is taken out of the `groups` that list it too, and a group left empty goes with it. A name in a group that never
  existed is still an error.
- a `${services.<name>.…}` reference to it becomes empty, with a warning that says which profile removed it (on the
  terminal, in the TUI and in `orbit validate`), so profiles that trim the stack combine with one that rewires URLs.
  Give the reference a default to choose the value: `${services.worker.url:-http://localhost:0}`.
- a `depends_on` on it is still an error that says which profile removed it: override that `depends_on` in the same
  profile.

## Tasks

A task is a command you run when you want it, not a service: orbit doesn't supervise it, it never starts with
`S` / `--up` and it isn't in the graph. It gets the same `env`, `env_file` and `shell` as the services (the
top-level ones, plus its own) and runs in the project root unless it has a `cwd`.

```bash
orbit run                        # lists the tasks
orbit run migrate                # runs it here, on your terminal; orbit exits with the task's exit code
orbit run test -- -run TestFoo   # what follows -- is appended to the command (quoted for the shell)
```

A script of several lines reads its arguments as `$1`, `$2`… (`$@`) with `args: positional`: they are passed to the
shell as positional parameters instead of being appended to the text (the task's name is `$0`). It needs a POSIX
shell (`sh`, `bash`, `zsh`…; on Windows, set `shell:`).

```yaml
tasks:
  release:
    args: positional             # default: append
    cmd: |
      version="$1"; notes="${2:-}"
      git tag "v$version" -m "$notes"
```

orbit interpolates `${VAR}` in every string, `cmd` included, so a shell variable written with braces is replaced by
orbit (with nothing, if it is not set) before the shell sees it: write `$${VAR}` (or `$VAR`) for the shell's own. A
`${VAR}` that is set nowhere and has no default is reported as a warning when orbit loads and by `orbit validate`,
with where it is. (In the example above, `${2:-}` is left alone: orbit only reads names that start with a letter or
`_`.)

- With `depends_on`, `orbit run` asks the orbit that has the project open (`orbit up`, the TUI or the daemon) to
  start those services and waits until they are ready. If nothing is running it tells you what to start.
- In the TUI, `!` lists the tasks (green `●` when their services are up, grey `●` when they need none, orange `○` when running it
  starts them first, red `✖` when one failed); `enter` runs the selected one. They are also in the command palette (`ctrl+p`, **Run task …**): the task runs in the floating console and
  stays open after it ends, showing `✓ done` or `✖ exit N`; any key closes it, `ctrl+]` hides it while it runs.
- Use a task for things you launch by hand (migrations, seeds, tests, lint). For a step that has to finish *before*
  a service starts, use a service with `oneshot: true` and make the service depend on it.
- Tasks can be added, changed or removed in [`orbit.local.yaml`](#local-overrides-orbitlocalyaml) too.

## Local overrides (`orbit.local.yaml`)

An optional `orbit.local.yaml` (or `.yml`) next to `orbit.yaml` is merged over it, so each developer can tweak the
project without touching the shared file. Keep it out of git (`echo orbit.local.yaml >> .gitignore`).

```yaml
# orbit.local.yaml
services:
  api:
    port: 4000                  # replaces the port
    env: { LOG_LEVEL: debug }   # added to / overrides the api env, the rest is kept
    depends_on: [postgres]      # lists replace the whole list
  worker: null                  # null removes a service (or any other key)
```

- Mappings are merged key by key; scalars and lists **replace** the value from `orbit.yaml`.
- `null` removes the key.
- `${VAR}` is interpolated after the merge, so it works the same in both files.
- Editing it shows `⟳ orbit.yaml changed · U` like any other config file, and `orbit validate` checks it too.
- It is ignored in a directory that only has a `docker-compose.yml`.

## Plugins

`plugins:` says which [plugins](plugins/index.md) the project uses, and a plugin can provide new values for a service's
`type:`, configured with `with:`:

```yaml
plugins:
  forge: true                  # the project needs it: orbit warns when it is not installed
  kube: { from: acme/orbit-kube, context: staging }   # the same, with settings; from: says where to install it
  noisy: false                 # off in this project

services:
  pods:
    type: k8s                  # provided by the kube plugin
    with: { namespace: shop }  # what the plugin accepts is up to the plugin
    depends_on: [db]           # dependencies, health, restart and logs work as in any service
```

`true`, or settings, means the project needs the plugin (orbit never installs it by itself); `false` turns it off in
this project. `from: owner/repo[@tag]` says where to install the plugin from, so the warning for a missing plugin gives
the exact command (`from` is not passed to the plugin as a setting). A type that no installed plugin provides is an error when loading, with the way out. `orbit validate`
asks the plugins to check the `with:` of their services. Changes to `plugins:` apply the next time orbit starts for the
project.

## Editor support

`orbit.schema.json` (shipped with the package) gives autocompletion, hover docs and
validation in editors with the [YAML language server](https://github.com/redhat-developer/yaml-language-server)
(VS Code's Red Hat YAML extension, Neovim, JetBrains…). `orbit init` writes the first line for you:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/JGoterris/orbit/main/orbit.schema.json
```

or map it in VS Code's `settings.json`: `"yaml.schemas": { "https://raw.githubusercontent.com/JGoterris/orbit/main/orbit.schema.json": "orbit.y*ml" }`.
`orbit validate` runs the same checks from the terminal or CI.

## Lifecycle hooks

`pre_start`, `post_start` and `post_stop` take a command, a `{ cmd, timeout }` or a
list of them (run in order, stopping at the first failure; default timeout 60s). They run on the host in the
service's `cwd`, with its environment plus `ORBIT_SERVICE`, `ORBIT_HOOK` and, in `post_stop` after the
service exited on its own, `ORBIT_EXIT_CODE`; their output goes to the service's log. They work on
`process`, `docker` and `compose` services.

- `pre_start` runs before every start (restarts included). If it fails, the service is `failed` and doesn't start.
- `post_start` runs once the service is ready and never blocks its dependents; if it fails it is logged and
  shown as the service's error, but the service stays up. Not allowed on `oneshot` tasks.
- `post_stop` runs whenever the service goes down: stopped, restarted, crashed or a finished `oneshot`. A
  restart waits for it. It doesn't run when orbit detaches or leaves an adopted container running.

## Environment variables

A service receives, from lowest to highest priority: your shell's
environment, the global `env_file`s, the service's `env_file`s (in order: the last one wins), and then the global
`env` and the service's `env` (inline values always win over files). Paths are relative to
`orbit.yaml`. Files are **re-read on every startup**, so after editing an `.env`
it's enough to restart the service (`r`). A required file that doesn't exist is an error when loading
the config and when starting. The service detail shows which files it uses and the log indicates how many
variables were loaded. In `compose` services, the environment is managed by compose itself (`env_file`
inside the `docker-compose.yml`).

The `.env` next to `orbit.yaml` (and the one next to each compose) is used to interpolate `${VAR}`
in the configuration, just like in docker compose. It is not injected into the services unless you
put it in `env_file`. The forms are compose's: `${VAR}`, `${VAR:-default}` (unset or empty) / `${VAR-default}`
(unset), `${VAR:?message}` / `${VAR?message}` (loading fails with the message, e.g. for a token that must be set)
and `${VAR:+alt}` / `${VAR+alt}` (`alt` when it is set). `$$` is left alone, so a shell `$$` in a `cmd` still works.

## Automatic ports and references between services

`port: auto` lets orbit choose a free port (between 10000 and 19999) for a service it runs (`process`, `docker` or a
plugin's type). The choice is remembered per project in its state dir (`ports.json`), so the service keeps its port
from one run to the next, and the TUI, the daemon and the CLI all see the same one. The detail of the service shows
`:14873 (auto)`.

Any string of `orbit.yaml` can refer to another service with `${services.<name>.port}` or `${services.<name>.url}`:
commands, env vars, health checks, `ports`, `url`, tasks… They work with fixed ports too, so a port is written once.
Inside a service, `${self.port}` and `${self.url}` are its own.

```yaml
services:
  postgres:
    image: postgres:16
    port: auto
    ports: ["${self.port}:5432"]                 # publish the chosen port
  api:
    cmd: bun run dev
    port: auto
    env:
      PORT: ${self.port}                         # tell the service which port to listen on
      DATABASE_URL: postgres://localhost:${services.postgres.port}/app
    depends_on: [postgres]
  web:
    cmd: vite --port ${self.port} --strictPort
    port: auto
    env: { VITE_API_URL: "${services.api.url}" }

tasks:
  migrate:
    cmd: npm run migrate
    env: { DATABASE_URL: "postgres://localhost:${services.postgres.port}/app" }
```

- `.port` is the service's `port:` (or the host port of its first `ports` mapping, or the one in the compose file).
- `${services.<name>.port:-8080}` (or `.url:-…`) gives a default for when the service is not there (not declared,
  or removed by a profile) or has no port: a reference with one never fails.
- `.url` is its `url:` when it has one, `http://localhost:<port>` otherwise. A `url:` may refer to ports, its own
  included, but not to another service's `url`.
- orbit only tells the service its port through what you write: pass it on in `env` or `cmd`, as above. Otherwise
  the service listens on its usual port and the default TCP health check on the chosen one never passes.
- References are resolved after profiles and `orbit.local.yaml` are applied, so a profile can add the service
  another one refers to. A reference to a service that does not exist (or has no port) is an error, as `orbit validate` shows.
- `${self.…}` only exists inside a service: in tasks and the global `env`, name the service.
- Not available on `compose` and `external` services: their ports are set elsewhere. You can still refer to them.
- If another program takes a remembered port, orbit moves the service to a free one when it starts it (after giving
  a previous run of the service a moment to let go of it) and says so in its log. The new port is applied like an
  edit of `orbit.yaml`: the running services that refer to it restart with the new value, and the ones waiting for it
  start with it. While `orbit.yaml` has edits you have not applied (`U`), it does not move: apply or undo them first.

### Several ports per service

A service that listens on more than one port (an application and its management or metrics port, a debugger, gRPC
next to HTTP…) gives each one a name, fixed or `auto`:

```yaml
services:
  api:
    cmd: ./mvnw spring-boot:run
    port:
      http: auto                                 # the first one is the main port
      management: auto
      debug: 5005
    env:
      SERVER_PORT: ${self.port.http}
      MANAGEMENT_SERVER_PORT: ${self.port.management}
    health: http://localhost:${self.port.management}/actuator/health/readiness
  web:
    cmd: vite --port ${self.port} --strictPort
    port: auto
    env: { API_URL: "${services.api.url}" }      # the main port: http://localhost:<http>
```

- `${self.port.<name>}` / `${services.<name>.port.<name>}` are each port. `.port` and `.url` are the first one, so
  what refers to a service with a single port keeps working when it gets more.
- Each `auto` port is chosen, remembered (`ports.json`) and moved when another program takes it like any other.
  orbit checks all of them before starting the service.
- The detail of the service in the TUI, `orbit status` and the MCP tools show them all
  (`http :14873 (auto) · management :14874 (auto)`).
- A profile or `orbit.local.yaml` merges the mapping as usual: `port: { http: auto, management: auto }` over fixed
  ones turns them automatic.

## Git worktrees

Each linked worktree of a repository (`git worktree add ../shop-feat-x`) is a copy of the project with its own
orbit: its own daemon, state and logs, side by side with the main worktree's. orbit notices it is in one by itself
(from the `.git` file git leaves there) and keeps the two copies apart:

- **Containers** of `docker` services are named after the worktree too (`orbit-shop-feat-x-db` instead of
  `orbit-shop-db`), and **compose projects** get its name (`shop` → `shop-feat-x`), so each copy runs its own.
- **Named volumes** of `docker` services get its name as well (`pgdata:/data` → `pgdata-feat-x:/data`): the
  worktree starts with empty data and never touches the main worktree's. Compose volumes follow the compose project.
  Bind mounts (`./data:/data`) are paths inside the worktree, already apart. Volumes in `docker_args` are left as
  written.
- **Ports**: `port: auto` gives each copy its own (see above). A fixed `port:` stays what it is, so the second copy
  that starts finds it taken; the error says so. To keep fixed ports in the main worktree and automatic ones in the
  copies, put the `auto` ones in a profile and list it in `worktrees.profiles` (below).
- The main worktree keeps the names it always had, so nothing that already runs there changes. The TUI header and
  `orbit projects` show which worktree a project is in (`⎇ feat-x`).

Every container orbit creates is labelled with the folder of the project (`orbit.root`), and orbit never adopts,
replaces or removes a container labelled for another folder. That also protects two clones of a repository that share
a project name: the second one to start a `docker` service is told to give one of them another `name:`.

What orbit does not run is not kept apart: copies that use the same `external` database, broker or cache share it
(migrations of one branch reach the others, consumers take each other's messages), and so do caches outside the
project (`~/.m2`, `~/.pnpm-store`…). Leave out of the copies what must not run twice with a profile in
`worktrees.profiles` (below).

Files git does not track (`.env`, `orbit.local.yaml`…) are not in a new worktree. `worktrees.copy` lists the ones
orbit copies from the main worktree when they are missing, before it reads them:

```yaml
worktrees:
  copy: [.env, orbit.local.yaml, "services/**/.env"]   # paths or globs, relative to orbit.yaml
```

A file the worktree already has is never overwritten, so its own edits stay. orbit says what it copied (on the
terminal, or as a toast in the TUI). `orbit worktree sync` copies them on demand.

### Settings of the copies

```yaml
worktrees:
  copy: [.env, orbit.local.yaml, web/.env, backend/.env]
  profiles: [worktree]          # active by default in a linked worktree, on top of default_profiles
  repos: [backend, web]         # nested repositories that get a worktree too (see below)
  base: [develop, main]         # where a new branch starts from: the first one that exists
  setup:                        # run in the new copy, in order, by `orbit worktree add`
    - cd web && pnpm install --frozen-lockfile
  dir: ../shop.wt               # where `orbit worktree add` puts copies (default: ../<repository>.wt)

profiles:
  worktree:
    services:
      api: { port: { http: auto, management: auto } }
      web: { port: auto }
```

- `profiles`: in a linked worktree they are active from the very first start, whoever starts it (you, `orbit up`, an
  agent over MCP), without remembering any `--profile`. `--profile`, `--no-profiles`, `ORBIT_PROFILES` and the saved
  selection still win, as they do over `default_profiles`. The main worktree and projects outside git ignore it;
  `orbit validate` checks the names anyway. A profile is also where a copy can leave out what must not run twice
  (`autostart: false` on a queue consumer that would steal the main worktree's messages).
- `setup` commands are run by the default shell (`sh`, or `cmd.exe` on Windows) in the folder of `orbit.yaml` of the
  new copy, on your terminal, with `ORBIT_WORKTREE` (its name) and `ORBIT_WORKTREE_ROOT` (that folder). The first one
  that fails stops `add`.
- `repos`, `copy` and `dir` are relative to `orbit.yaml`, and `repos` and `copy` must stay inside the project.
- `worktrees` can only be set in `orbit.yaml` (not in `orbit.local.yaml` or a profile), and orbit does not interpolate
  it: `$VAR` in `setup` is the shell's.

### `orbit worktree`

```bash
orbit worktree add feat-x                 # branch feat-x, in ../shop.wt/feat-x
orbit worktree add fix --branch bug/123 --path ~/copies/fix
orbit worktree ls                         # NAME, BRANCH, ORBIT (running / stopped), PATH
orbit worktree rm feat-x                  # stops its orbit and removes its worktrees
orbit worktree sync                       # (in a copy) bring over the worktrees.copy files it lacks
```

They work from the main worktree or from any copy: the copies are always made from, and listed against, the main
worktree. A copy is named by its folder (what `ls` shows in NAME); `rm` also takes its path.

`add` makes the worktree of the repository that holds `orbit.yaml` and then one of each `worktrees.repos`, all on
the same branch (`--branch`, default: the name of the copy). For each repository that branch is:

1. its local branch of that name, if there is one;
2. else origin's (the new local branch tracks it);
3. else a new branch from the first of `base` that exists, origin's before the local one. It does not track the base,
   so a `git push` does not go to `develop`. If none of `base` exists, `add` fails. Without `base` it starts from
   origin's default branch (`origin/HEAD`), or else from the current commit.

Each repository is fetched from origin first; a fetch that fails (no network) is only a warning. Then `add` copies
`worktrees.copy` (only now that every folder is a worktree: copying `web/.env` first would create `web/` and keep git
from making the worktree there) and runs `setup`, and prints the `cd` to the new copy. The folder of the copy must not
exist or be empty, and every entry of `repos` must be a repository, which is checked before anything is created. If a
later step fails it says what it had created and undoes nothing: finish by hand, or `orbit worktree rm <name> --force`.

`ls` lists the main worktree and every copy, with its branch (and the one of a nested repository that is on another
branch), whether its orbit is running, and where its `orbit.yaml` is.

`rm` stops the copy's orbit (`orbit down` there), then removes the worktrees of `repos` and the main one. Before that
it checks all of them and refuses, removing and stopping nothing, if any has uncommitted changes (untracked files
included; the ones `worktrees.copy` brought over do not count) or commits that are on no remote (ahead of its
upstream, or on no remote branch at all; a repository without remotes is not checked). `--force` removes them anyway.
**Branches are never deleted**, so committed work is never lost.

`sync` copies the files of `worktrees.copy` the current copy lacks, without waiting for the next load. It never
overwrites a file.

### Several repositories in one folder

orbit tells a copy apart by the `.git` file git leaves in a linked worktree, so the folder of `orbit.yaml` has to be
in a repository. When it is a plain folder that holds several repositories, make it a small repository of its own
that tracks only `orbit.yaml` (and whatever else belongs to the whole workspace), and list the others in
`worktrees.repos`:

```gitignore
# .gitignore of the workspace folder: ignore everything but these
/*
!/.gitignore
!/orbit.yaml
```

```
workspace/              ← git repository: .gitignore + orbit.yaml
├── orbit.yaml          ← worktrees.repos: [backend, web]
├── backend/            ← its own repository (ignored by the workspace's)
└── web/                ← its own repository
```

`orbit worktree add feat-x` then gives `../workspace.wt/feat-x/` a worktree of the workspace (with `orbit.yaml`),
and inside it worktrees of `backend` and `web`, all on `feat-x`. Inside a copy, orbit also waits to copy a file of
`worktrees.copy` that lies in one of `repos` until that repository has its worktree there.

`orbit.yaml` must be **committed** in the workspace repository: a worktree only has what its branch tracks, so a copy
made from a branch without it has no `orbit.yaml` (`orbit worktree add` warns about it). Commit the changes to
`orbit.yaml` there too, so that new copies get them.

## Healthchecks

`health` accepts shortcuts: `"http://…"`, `"tcp:5432"`, `"container"` or a command (`"pg_isready"`).
