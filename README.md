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

Replies are streamed. A reply that breaks off fails the turn, and none of its tool calls run.

Switch model with `/model` and reasoning effort with `/effort` (or `-effort`, `OMEGA_EFFORT`, `"effort"` in settings). `default` leaves the model's own level. The full screen interface shows reasoning summaries when the model sends them; Ctrl-T hides them.

Claude accepts earlier reasoning only if the system prompt and tools are unchanged. After `/prompt`, `/tools`, `/plugins`, or resuming on a later day, omega leaves the older reasoning out of requests. The conversation itself is kept.

The OpenAI-compatible providers (OpenRouter included) do not send reasoning back on later turns. Some reasoning models may reject or do worse on tool calls because of that.

## Cost

The status line shows what the conversation has cost since omega started, or since `/new` or `/resume`; `/session` shows it too. OpenRouter reports the cost itself. For other providers omega multiplies the tokens by the prices in `~/.omega/prices.json`, in dollars per million tokens, keyed by `provider/model`.

It comes with Claude's list prices as of December 2026. Add your own for other models, such as `"openai/<model>": {"input": 0, "output": 0, "cache_read": 0, "cache_write": 0}`. A model without a price shows no cost, and a `+` means some calls could not be priced.

It is an estimate: it leaves out calls that failed or were stopped, discounts, and surcharges such as US-only inference. Check your provider's bill for the real figure.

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
      "plain": false,
      "env": {"OPENROUTER_API_KEY": "..."},
      "headers": {"X-Client-Id": "my-id"},
      "plugins": "~/my-plugins",
      "system": "prompt.md"
    }

Later files win over earlier ones, environment variables win over files, and flags win over both.

Project files can set only `provider`, `model`, `effort`, `maxSteps` and `plain`. A folder you cloned must not be able to redirect your API key or load its own code without asking (see Sharing plugins), so `env`, `headers`, `plugins` and `system` work only in your own file. If your file holds an API key, run `chmod 600 ~/.omega/settings.json`.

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

The status line shows the provider, model, effort, total input and output tokens, how full the context window is, and the time since the last message. The window size comes from the provider's model list (Claude and OpenRouter give it); without it, you see the context in tokens instead of a percentage. Totals start from zero after `/new`, `/resume` or a restart. When a tool needs approval, pick with the arrows, or type `y` (this once) or `a` (always, for this session), then press Enter. It starts on No, and any other text declines.

| Command | Does |
|---|---|
| `/model [provider] [name]` | Pick a model, from any provider |
| `/effort [level]` | Set reasoning effort |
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

Web search needs `BRAVE_API_KEY`, or `SEARXNG_URL` pointing to your own SearXNG with JSON output enabled.

## What is where

| Path | Job |
|---|---|
| `agent.go` | The loop, and the session log |
| `host.go` | Loads plugins, routes tools, hooks and events |
| `plugin.go` | Runs one plugin process |
| `serve.go`, `provider.go` | The built-in provider plugins and the model APIs |
| `app.go`, `commands.go` | Slash commands, switching model, turning things on and off |
| `thinking.go` | Leaves out reasoning the API would now reject |
| `stream.go` | Reads streamed replies |
| `settings.go` | Reads `settings.json` |
| `headers.go` | Your own HTTP headers |
| `main.go` | Flags, commands and the line-by-line interface |
| `tui.go` | Full-screen terminal interface |
| `plugins/prompt` | The system prompt: one file per choice in `prompts/` |
| `plugins/anthropic`, `openai`, `openrouter`, `manual` | Model providers |
| `plugins/system` | Commands and files |
| `plugins/web` | Search and page reading |
| `plugins/skills` | Loads the guides in `library/`: research, UI design |
| `plugins/permissions` | Allow, ask or block: edit `rules.json` |
| `plugins/telemetry` | OpenTelemetry traces |
| `sdk/` | Python helper for writing plugins |

Read `agent.go` first.

## Customize

These paths are under `~/.omega`. The `plugins/` folder in the source is what gets built into the binary.

- **Turn a plugin off:** set `"disabled": true` in its `plugin.json`, then `/reload`.
- **Add a skill:** put a `.md` file in `skills/`, then `/reload`.
- **Change the system prompt:** edit `plugins/prompt/prompts/default.md`, or add a `.md` file beside it for a new `/prompt` choice.
- **Use another plugin folder instead:** `-plugins`. It needs a provider plugin, and a prompt plugin unless you want no system prompt.
- **Add a plugin:** copy `examples/hello-node` into `plugins/`, then `/reload`. See PROTOCOL.md.
- **Use an MCP server (stdio):** add `plugins/<name>/plugin.json`:

      {"name": "files", "protocol": "mcp", "command": ["npx", "-y", "@modelcontextprotocol/server-filesystem", "/some/folder"]}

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

omega creates nothing in your project. The standard plugins are built into the binary; on start it writes any that are missing to `~/.omega/plugins`. After an update it replaces only the files you have not changed, and warns about the others. To get a fresh copy of one, delete it. Turn one off with `"disabled": true`, as a deleted one comes back.

## Turning plugins on

The standard plugins are off in every project, apart from `prompt`, `permissions` and the provider of the model in use. With nothing else on, the model can only talk. In the project, turn on what you need:

    /plugins on system      files and commands
    /plugins on skills
    /plugins on web
    /plugins on telemetry

omega remembers this for the folder you started it in, in `~/.omega/projects.json`. A project cannot turn plugins on for itself. `/model` starts another provider when you pick it. Plugins you add yourself are on unless their `plugin.json` says otherwise, and a `-plugins` folder is loaded whole.

## Sharing plugins

A plugin is a folder, so share it by copying or `git clone`-ing it into `~/.omega/plugins/` (you, in every project) or a project's `.omega/plugins/` (its team).

A project's plugins cannot replace one of yours of the same name, and their hooks run before `permissions` (a `priority` above 999 counts as 999). Python plugins can `from omega_plugin import Plugin` from any folder.

omega asks before it runs a project plugin, and again if any file in its folder changes, so keep files the plugin writes somewhere else. The answers are kept in `~/.omega/trusted.json`. The check covers only the plugin's own folder, not programs or files it uses outside it. With `-p` or piped input there is no one to ask: an untrusted plugin is skipped, or stops the run if it is `fail_closed`. Links are not allowed inside a project plugin.

A project's skills are text the model is offered as instructions, and are loaded without asking. Tool permissions still apply.

Keep `.omega/settings.local.json` out of version control.

## Telemetry

Traces always go to `~/.omega/traces.jsonl`. Set `OTEL_EXPORTER_OTLP_ENDPOINT` (and `OTEL_EXPORTER_OTLP_HEADERS` if it needs a login) to send them to any OTLP/HTTP collector that accepts JSON. They hold names, timings and token counts, not content. The session files in `~/.omega/sessions` do hold full content.

## Safety

- Plugins run with your full user rights. Only install, or trust, ones you have read.
- `permissions` is a seat belt, not a sandbox: text rules can be worked around. For unattended work, run omega in a container or VM.
- If a `fail_closed` plugin crashes, tool calls are blocked instead of let through.
- Plugins see only the environment variables their manifest lists.

## Not built yet

A web interface, installing plugins from inside omega, context compaction for long sessions (the `before_model` hook is the place for it), subagents, parallel tool calls, MCP over HTTP.

## Test

    go test ./...        # also needs Node, for the example plugin
