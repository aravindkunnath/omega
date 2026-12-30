# omega

A small agent runner where every feature is an external plugin: tools, guards, telemetry, the model providers and the system prompt. The core is Go; its only dependencies are the Bubble Tea libraries for the terminal interface. Plugins are separate processes, so they can be written in any language.

## Run

Needs Go 1.24+ and Python 3.9+ (for the bundled plugins). On Windows, change `python3` to `python` in each `plugin.json`.

    go build -o omega .

    ./omega -provider manual            # no API key: you play the model

Run it from the folder you want it to work in. The binary carries the standard plugins and writes them to `~/.omega/plugins`, so you can copy it anywhere. In manual mode, type a call such as `read_file {"path":"README.md"}`.

Examples use bash/zsh. In fish, write `set -x NAME value` instead of `export NAME=value`.

## Models

    export ANTHROPIC_API_KEY=...
    ./omega                             # Claude

    export OPENAI_API_KEY=...
    ./omega -provider openai -model <name>

    export OPENROUTER_API_KEY=...
    ./omega -provider openrouter -model <vendor/name>   # ids at openrouter.ai/models

    OPENAI_BASE_URL=http://localhost:11434/v1 ./omega -provider openai -model <name>   # Ollama

`ANTHROPIC_BASE_URL` and `OPENROUTER_BASE_URL` change where those two providers connect. Set `OMEGA_PROVIDER` and `OMEGA_MODEL` to change the defaults.

The model providers are plugins too (`plugins/anthropic`, `openai`, `openrouter`, `manual`). Each sees only its own API key. A plugin in any language can add another.

With Claude, the conversation is cached, so each step pays full price only for what is new. That covers the `anthropic` provider and `anthropic/...` models on OpenRouter.

Replies are streamed. A reply that breaks off fails the turn, and none of its tool calls run.

Switch model with `/model` and reasoning effort with `/effort` (or `-effort`, `OMEGA_EFFORT`, `"effort"` in settings). `default` leaves the model's own level. The full screen interface shows reasoning summaries when the model sends them; Ctrl-T hides them.

Claude accepts earlier reasoning only if the system prompt and tools are unchanged. After `/prompt`, `/tools`, `/plugins`, or resuming on a later day, omega leaves the older reasoning out of requests. The conversation itself is kept.

The OpenAI-compatible providers (OpenRouter included) do not send reasoning back on later turns. Some reasoning models may reject or do worse on tool calls because of that.

## Cost and budget

omega has no price list. It shows cost only when the provider reports it with each reply, which of the built-in ones only OpenRouter does. The status line and `/session` then show what the conversation has cost since omega started, or since `/new` or `/resume`; a `+` means some calls reported nothing. A provider plugin can report it too (see PROTOCOL.md).

`-budget 0.50` (or `OMEGA_BUDGET`, or `"budget": 0.5` in settings) stops a prompt once it has cost that many dollars, subagents and summaries included. Cost is known only after a call, so the call that crosses the line is paid for, and calls already running in parallel may add to it. A provider that reports no cost, such as `anthropic` or `openai`, is not limited: omega says so and carries on. Each prompt starts again from zero.

It is not your bill: it leaves out calls that failed or were stopped. Check your provider for the real figure.

## Settings

omega reads `settings.json` files. Every key is optional.

| File | For |
|---|---|
| `~/.omega/settings.json` | You, in every folder |
| `.omega/settings.json` | A project, shared |
| `.omega/settings.local.json` | A project, you only (keep it out of version control) |

    {
      "provider": "openrouter",
      "model": "vendor/name",
      "effort": "high",
      "maxSteps": 80,
      "budget": 2,
      "plain": false,
      "env": {"OPENROUTER_API_KEY": "..."},
      "headers": {"X-Client-Id": "my-id"},
      "plugins": "~/my-plugins",
      "system": "prompt.md"
    }

Later files win over earlier ones, environment variables win over files, and flags win over both.

Project files can set only `provider`, `model`, `effort`, `maxSteps`, `plain` and `budget` (which they can lower, not raise). A folder you cloned must not be able to redirect your API key or load its own code without asking (see Sharing plugins), so `env`, `headers`, `plugins` and `system` work only in your own file. If your file holds an API key, run `chmod 600 ~/.omega/settings.json`.

Tool permissions are set separately, in `~/.omega/plugins/permissions/rules.json`.

### Custom HTTP headers

To send your own headers with model requests, such as a client id, repeat `-header`, or set `OMEGA_HEADERS` to a JSON object:

    ./omega -header "X-Client-Id: my-id" -header "User-Agent: omega"

    export OMEGA_HEADERS='{"X-Client-Id":"my-id"}'

A flag wins over the variable, and both replace built-in headers of the same name. Put secrets in the variable, as other users of the machine can see flags.

## Interface

In a terminal, omega opens full screen.

| Key | Does |
|---|---|
| Enter | Send, or pick the highlighted entry |
| `/` | Show commands; Up/Down choose, Tab completes |
| Shift-Tab | Pick reasoning effort |
| Ctrl-T | Show or hide reasoning |
| PgUp / PgDn | Scroll |
| Esc | Close a picker or clear the line |
| Ctrl-C | Stop the current turn, or quit when idle |

The status line shows the provider, model, effort, total input and output tokens (with how much of the input came from the cache), how full the context window is, and the time since the last message. The window size comes from the provider's model list (Claude and OpenRouter give it); without it, you see the context in tokens instead of a percentage. Totals start from zero after `/new`, `/resume` or a restart. When a tool needs approval, pick with the arrows, or type `y` (this once) or `a` (always, for this session), then press Enter. It starts on No, and any other text declines.

| Command | Does |
|---|---|
| `/model [provider] [name]` | Pick a model, from any provider |
| `/effort [level]` | Set reasoning effort |
| `/plan [on\|off]` | Turn plan mode on or off (see Plan mode) |
| `/tasks [stop [id]]` | List or stop background subagents |
| `/jobs` | List background commands (from `system`) |
| `/todos` | Show the model's task list (from `interact`) |
| `/paste` | Attach the image on the clipboard (also Ctrl-V) |
| `/tools [on\|off name]` | Turn tools on or off |
| `/plugins [on\|off name]` | Turn plugins on or off, remembered per project for the standard ones |
| `/prompt [name]` | Pick the system prompt (from the `prompt` plugin) |
| `/new`, `/resume [file]` | Start or continue a conversation |
| `/reload`, `/session`, `/help`, `/quit` | |

In pickers, type to filter; Space toggles tools and plugins. Tools you turn on or off last until you quit, as do your own plugins; to keep one of those off, set `"disabled": true` in its `plugin.json`. Turning off a guard (a `fail_closed` plugin, such as `permissions`) takes a second press, or `/plugins off <name> confirm`.

Plugins can register their own slash commands, with their own pickers.

Use `-plain` for a line-by-line interface; it is also used when input or output is piped.

| Flag | Does |
|---|---|
| `-p "prompt"` | Run one prompt and exit |
| `-resume <file>` | Continue a session file |
| `-system <file>` | Use this file as the system prompt |
| `-effort <level>` | Reasoning effort |
| `-plugins <folder>` | Plugin folder (also `OMEGA_PLUGINS`); default is `~/.omega/plugins` |
| `-max-steps <n>` | Model calls allowed per prompt (default 50) |
| `-budget <dollars>` | Stop a prompt past this cost (see Cost and budget) |
| `-plan` | Start in plan mode |
| `--unsafe` | Run without the sandbox (see Sandbox) |

Web search needs `BRAVE_API_KEY`, or `SEARXNG_URL` pointing to your own SearXNG with JSON output enabled.

## What is where

| Path | Job |
|---|---|
| `agent.go` | The loop, and the session log |
| `host.go` | Loads plugins, routes tools, hooks and events |
| `plugin.go` | Runs one plugin process |
| `serve.go`, `provider.go` | The built-in provider plugins and the model APIs |
| `mcphttp.go` | The bridge to MCP servers over HTTP |
| `plugincmd.go` | `omega plugin add`, `update` and `list` |
| `sandbox.go` | What each plugin may touch |
| `app.go`, `commands.go` | Slash commands, switching model, turning things on and off |
| `thinking.go` | Leaves out reasoning the API would now reject |
| `stream.go` | Reads streamed replies |
| `settings.go` | Reads `settings.json` |
| `headers.go` | Your own HTTP headers |
| `main.go` | Flags, commands and the line-by-line interface |
| `tui.go` | Full-screen terminal interface |
| `plugins/prompt` | The system prompt: one file per choice in `prompts/` |
| `plugins/anthropic`, `openai`, `openrouter`, `manual` | Model providers |
| `plugins/system` | Commands, files and search |
| `plugins/web` | Search and page reading |
| `plugins/skills` | Loads skills, such as the guides in `library/`: research, UI design, the sandbox |
| `plugins/instructions` | Adds the folder's `AGENTS.md` to the system prompt |
| `plugins/compact` | Summarizes older turns when the context fills up |
| `plugins/subagent` | The `task` tool: hand work to a fresh conversation |
| `plugins/interact` | Task list, and questions to you |
| `plugins/permissions` | Allow, ask or block: edit `rules.json` |
| `plugins/telemetry` | OpenTelemetry traces |
| `sdk/` | Python helper for writing plugins |

Read `agent.go` first.

## Customize

These paths are under `~/.omega`. The `plugins/` folder in the source is what gets built into the binary.

- **Turn a plugin off:** set `"disabled": true` in its `plugin.json`, then `/reload`.
- **Add a skill:** put a `.md` file in `skills/`, or a folder with a `SKILL.md` (see Skills), then `/reload`.
- **Change the system prompt:** edit `plugins/prompt/prompts/default.md`, or add a `.md` file beside it for a new `/prompt` choice.
- **Use another plugin folder instead:** `-plugins`. It needs a provider plugin, and a prompt plugin unless you want no system prompt.
- **Add a plugin:** copy `examples/hello-node` into `plugins/`, then `/reload`. See PROTOCOL.md.
- **Use an MCP server (stdio):** add `plugins/<name>/plugin.json`:

      {"name": "files", "protocol": "mcp", "command": ["npx", "-y", "@modelcontextprotocol/server-filesystem", "/some/folder"]}

- **Use an MCP server (HTTP):** give its address instead. Variables named in `env` can be used in header values:

      {"name": "tracker", "url": "https://example.com/mcp",
       "headers": {"Authorization": "Bearer ${TRACKER_TOKEN}"}, "env": ["TRACKER_TOKEN"]}

  This is the Streamable HTTP transport. Servers that need a browser login (OAuth), and the older SSE-only transport, are not supported.

## Plan mode

`/plan` (or `-plan`) has the model look and plan, and change nothing. omega enforces it: only tools marked read-only run, such as `read_file`, `search_files`, the web tools and subagents, which are in plan mode too. `run_command` does not run. MCP tools run if their server marks them read-only, which omega takes its word for. When the model has a plan it shows it to you; approve it and plan mode ends and the work starts, or decline and say what to change.

## Images and PDFs

Name a file with `@` to attach it: `what is wrong here? @screenshot.png`, or `@"a name with spaces.pdf"`. PNG, JPEG, GIF, WebP (up to 3.75 MB each) and PDF are sent, 20 MB together at most. The model can also look at them itself with `read_file`, and MCP tools can return them. The model in use must accept them. In the full screen interface, Ctrl-V or `/paste` saves the image on the clipboard to `~/.omega/pasted/` and names it in your prompt; if your terminal keeps Ctrl-V for itself, use `/paste`. It needs `wl-paste` (Wayland) or `xclip` (X11) on Linux, and uses what macOS and Windows have, WSL included. With no image there, Ctrl-V pastes text.

## Background work

With `system` on, the model can start a command in the background, such as a server or a long build, read its output later and stop it. It hears that one has ended with its next tool result. Background commands stop when omega exits, or when plugins restart (`/reload`).

## Task lists and questions

With `/plugins on interact`, the model keeps a task list for longer work, shown as it changes (`/todos` shows it again), and can ask you to choose between options. Pick with the arrows, tick several with Space where allowed, or type your own answer; Esc declines. In plain mode, type the numbers. With `-p` or piped input there is nobody to ask, and subagents cannot ask.

## Long sessions, project instructions and subagents

Each is a standard plugin, off until you turn it on:

    /plugins on instructions    follow the folder's AGENTS.md
    /plugins on compact         summarize older turns as the context fills up
    /plugins on subagent        let the model hand off tasks

`instructions` reads `AGENTS.md` from the folder you start omega in, when it starts.

`compact` acts at 80% of the model's context window, or at 100,000 tokens if the provider does not give it; set `OMEGA_COMPACT_AT` (in tokens) to choose. The session file keeps everything. Summaries are kept in `~/.omega/compact/`, and cost a model call each. Reasoning from before a summary is not sent again.

`subagent` adds the `task` tool. A subagent has the same permissions, asks you for approval as usual, and returns only its last reply. It cannot start another. Its conversation is saved under the project's sessions, in `tasks/`.

**Agent types** are markdown files in `~/.omega/agents/` or a project's `.omega/agents/`, loaded like skills. `explore`, which only reads, comes built in.

    ---
    name: reviewer
    description: Reviews a change for bugs
    tools: read_file, search_files
    model: a-smaller-model
    ---
    Report only real bugs, with file and line.

`tools` limits what it gets, and `model` picks another model of the same provider; both are optional.

**In a worktree**, a subagent (asked to, or with `isolation: worktree` in its type) changes a fresh checkout of the last commit, with plugins of its own confined to it, so your uncommitted changes are not there and it cannot disturb them. It needs a git repository. What it changed comes back as a patch in `~/.omega/worktrees/`, which `git apply` puts into your files; the worktree is removed. Ignored files are not in the patch, and patches are kept until you delete them. With `--unsafe`, nothing keeps it from writing outside its worktree.

**In the background**, a subagent carries on while you and the main agent do other things, for as long as omega runs. It never asks you anything: it runs what you have already permitted, by an `allow` rule or by answering "always" this session, and whatever would still ask is declined. To let it write files unasked, answer "always" to a `write_file` approval, or in `rules.json` take `write_file|edit_file` out of `ask` and add it to `allow` (`ask` is checked first, and this applies to the main agent too). See them with `/tasks`; the model reads an answer with `task_output`, and is told of finished ones with your next prompt. Its cost counts against the budget of the prompt running at the time. While any runs, plugins and tools cannot be turned on or off, and `/new` and `/resume` stop them.

When the model asks for several tools at once, those that only read (reading files, the web, skills, subagents, and MCP tools marked read-only) run at the same time. The rest run one at a time, in order, across subagents too.

## Skills

The `skills` plugin takes a markdown file whose first line is `description: when to use it`, or a folder in the style of Claude Code:

    skills/release-notes/
      SKILL.md        --- name, description --- and then the instructions
      collect.sh      scripts and files the instructions use

The model sees each name and description, and loads the rest when a task fits. Scripts run through `run_command`, so turn `system` on, and you are asked before they run.

## Folders

    ~/.omega/                     yours, for every project
      settings.json
      plugins/                    the standard plugins, and yours
      skills/                     your skills
      sdk/                        Python helper for plugins
      sessions/<project>-<id>/    conversations, kept apart by project
      logs/, traces.jsonl
      trusted.json                project plugins you have trusted

    <project>/.omega/             optional, only what the project adds
      plugins/                    run once you trust them
      skills/                     loaded without asking
      settings.json, settings.local.json

omega creates nothing in your project, apart from the empty folders the sandbox needs on Linux (see Sandbox). The standard plugins are built into the binary; on start it writes any that are missing to `~/.omega/plugins`. After an update it replaces only the files you have not changed, and warns about the others. To get a fresh copy of one, delete it. Turn one off with `"disabled": true`, as a deleted one comes back.

## Turning plugins on

The standard plugins are off in every project, apart from `prompt`, `permissions` and the provider of the model in use. With nothing else on, the model can only talk. In the project, turn on what you need:

    /plugins on system      files and commands
    /plugins on skills
    /plugins on web
    /plugins on telemetry

omega remembers this for the folder you started it in, in `~/.omega/projects.json`. A project cannot turn plugins on for itself. `/model` starts another provider when you pick it. Plugins you add yourself are on unless their `plugin.json` says otherwise, and a `-plugins` folder is loaded whole.

## Sharing plugins

A plugin is a folder, so share it as a git repository with `plugin.json` at its top:

    omega plugin add <git url>      # into ~/.omega/plugins, after showing what it runs
    omega plugin update [name]      # show what changed, then ask
    omega plugin list

Then `/reload`. You can also copy a folder there, or into a project's `.omega/plugins/` (its team).

A project's plugins cannot replace one of yours of the same name, and their hooks run before `permissions` (a `priority` above 999 counts as 999). Python plugins can `from omega_plugin import Plugin` from any folder.

omega asks before it runs a project plugin, and again if any file in its folder changes, so keep files the plugin writes somewhere else. The answers are kept in `~/.omega/trusted.json`. The check covers only the plugin's own folder, not programs or files it uses outside it. With `-p` or piped input there is no one to ask: an untrusted plugin is skipped, or stops the run if it is `fail_closed`. Links are not allowed inside a project plugin.

A project's skills are text the model is offered as instructions, and are loaded without asking. Tool permissions still apply.

Keep `.omega/settings.local.json` out of version control.

## Telemetry

Traces always go to `~/.omega/traces.jsonl`. Set `OTEL_EXPORTER_OTLP_ENDPOINT` (and `OTEL_EXPORTER_OTLP_HEADERS` if it needs a login) to send them to any OTLP/HTTP collector that accepts JSON. They hold names, timings and token counts, not content. The session files in `~/.omega/sessions` do hold full content.

## Sandbox

Every plugin, and every command it starts, runs in a sandbox: `sandbox-exec` on macOS, [bubblewrap](https://github.com/containers/bubblewrap) on Linux and WSL2. What is not listed is refused, and there is no way to retry outside it.

On Linux and WSL, install the `bubblewrap` package. It needs unprivileged user namespaces: WSL1 has none, and Ubuntu 24.04 and later limit them with AppArmor, so there `bwrap` needs a profile that allows them.

| Plugin | Project folder | Network |
|---|---|---|
| `system` | read and write | no |
| `web`, `telemetry`, model providers, MCP servers by URL | none | yes |
| anything else, including a new one | read only | no |

All of them can also read the system, your toolchains (including what is on your `PATH`), the plugin folders, `~/.gitconfig`, `~/.rustup` and `~/go/pkg/mod`. With `~/.local/bin` on your `PATH`, they read `~/.local/bin` and `~/.local/lib`, not the app data beside them, so a tool that keeps its files elsewhere in there may need `read` in the plugin's manifest. The rest of your home folder, the keychain, `sudo`, other apps and processes outside the sandbox are out of reach. Each gets a temporary folder of its own, where caches go, so they start empty in each run.

Inside the project, `.git/config`, `.git/hooks`, `.omega/` and `.claude/` cannot be changed: they could run something later, outside the sandbox. So commands that write git config, such as `git remote add`, fail.

With no network, `npm install`, `go mod download` and `git push` fail. So do tests that open a local port on macOS; on Linux they get a loopback of their own. Run those yourself.

Linux and WSL differ in a few ways:

- A path that is not listed looks missing rather than refused. `/tmp` is empty and read-only apart from the plugin's own folder, and `/run` and `/var` are not there, so neither are your SSH agent, D-Bus or Docker.
- bubblewrap can only protect what exists. In a project without `.git`, `.omega/` or `.claude/`, omega leaves an empty folder for each when a plugin that writes the project starts, so run `git init` yourself. `.git/hooks`, `.omega/` and `.claude/` in subfolders are protected only if they are there at that start.
- omega refuses to protect a link: if `.claude`, `.omega`, `.git/config` or `.git/hooks` is one, the `system` plugin does not start.
- On WSL, keep the project in the Linux filesystem: a writable project on a Windows drive (`/mnt/c`) is refused, as names there ignore case. Windows programs do not run in the sandbox.

**`omega --unsafe`** runs without the sandbox, with your full user rights. It is only a flag: no settings file can turn the sandbox off. omega needs it on Windows outside WSL, where it has no sandbox, and when started in your home folder or above. It never runs as root, with or without the flag.

When the sandbox gets in the way, the `sandbox` skill has the model work out why and suggest the narrowest fix; it needs `/plugins on skills`.

A plugin asks for more in its manifest (see PROTOCOL.md), and you are shown what before you add or trust it.

Limits: the agent can still change files you later run yourself, such as a `Makefile`, so read the diff. The model provider sees what the agent reads, and `web_fetch` can carry text out in an address. To run code you do not trust, use a virtual machine.

## Safety

- Without the sandbox (`--unsafe`), plugins run with your full user rights. Only install, or trust, ones you have read.
- `AGENTS.md` and project skills are text the model is told to follow. Read them in a folder you did not write.
- `permissions` decides what runs without asking. Its text rules can be worked around; the sandbox is what holds.
- If a `fail_closed` plugin crashes, tool calls are blocked instead of let through.
- Plugins see only the environment variables their manifest lists.

## Not built yet

A web interface, and browser logins (OAuth) for MCP servers.

## Test

    go test ./...        # also needs Node, for the example plugin
