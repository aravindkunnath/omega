# Plugin protocol

A plugin is a folder with a `plugin.json` and a program. omega starts the program and exchanges JSON-RPC 2.0 messages, one per line, on stdin and stdout. Write logs to stderr: they go to `~/.omega/logs/<name>.log`. Exit when stdin closes.

## plugin.json

| Field | Meaning |
|---|---|
| `name` | Unique name. Defaults to the folder name |
| `command` | Program and arguments. `${PLUGIN_DIR}` is the plugin's folder, `${OMEGA}` the omega binary |
| `protocol` | `native` (default) or `mcp` |
| `url`, `headers` | An MCP server over HTTP, in place of `command`. Header values may use `${NAME}` for a variable listed in `env` |
| `priority` | Hook order, lowest first. Permissions is 1000, so it checks the final input |
| `fail_closed` | If the plugin fails, block. Use it for guards |
| `timeout_ms` | Per request. Default 120000 |
| `env` | Names of environment variables to pass in |
| `disabled` | Skip this plugin |
| `sandbox` | What it needs beyond the defaults, below |

## Sandbox

A plugin starts with read access to the project, no network, and a temporary folder in `TMPDIR` (see README.md). `sandbox` asks for more:

| Field | Meaning |
|---|---|
| `network` | `true` for network access |
| `project` | `"none"`, `"read"` or `"write"`. Default `"read"`, or `"none"` with network |
| `state` | Files and folders under `~/.omega` it may write, such as `["compact"]` |
| `read` | Other files and folders it may read. `~/` is your home folder |

A plugin can live in `~/.omega/plugins/` or a project's `.omega/plugins/` (see README.md). omega sets `PYTHONPATH` to the Python helper's folder.

## Requests to answer

**`initialize`**: return what you offer. Every field is optional.

    {"tools": [...], "hooks": [...], "events": [...], "commands": [{"name", "description"}], "prompt": "added to the system prompt", "providers": [{"name", "description"}]}

Prompts are joined in `priority` order, so the base prompt has priority -100.

A tool is `{"name", "description", "inputSchema"}`, and optionally `"parallel": true` if it only reads and may run beside others, or `"agent": true` if it starts subagents, which then do not get it. For an MCP tool, `annotations.readOnlyHint` means parallel.

**`tools/call`** `{"name", "arguments"}`: return `{"content": "text", "isError": false}`. `content` may instead be a list of blocks, `{"type": "text", "text"}`, `{"type": "image", "data"}` or `{"type": "document", "data"}`, with `data` in base64: PNG, JPEG, GIF or WebP images, and PDF documents. In Python, return `Blocks().text(...).file(data)`.

**`hook`** `{"name", "payload"}`: return `{"action", "reason", "payload", "message"}`. The action is `continue`, `ask` or `block`. Include `payload` only to replace it. A `message`, if set, is shown to the user as a status line; the model does not see it.

**`command`** `{"name", "args"}`: run a slash command registered by this plugin. Return `{"output": "text", "quit": false}`. Set `quit` to `true` to exit omega. Two optional fields:

- `"prompt"`: replaces this plugin's part of the system prompt.
- `"options": [{"value", "label", "detail", "active"}]`: the full screen interface shows a picker. Picking one runs the command again with `value` as `args`.

## Model providers

A plugin that listed `providers` also answers these. Each has `provider`, and `headers` (the user's extra HTTP headers, if any).

| Request | Params | Result |
|---|---|---|
| `check` | `model`, may be empty | `{"model": "the one to use"}`, or an error saying what is missing |
| `models` | | `{"models": [{"id", "name", "efforts", "context"}]}`; `context` is the window in tokens |
| `complete` | `model`, `system`, `messages`, `tools`, `effort`, `stream`, `thinking` | `{"content": [blocks], "stop", "input_tokens", "output_tokens"}`, and optionally `cost` in dollars, which omega shows and counts against the budget |

Blocks are `{"type": "text", "text"}` or `{"type": "tool_use", "id", "name", "input"}`. `messages` also hold `{"type": "tool_result", "tool_use_id", "content", "is_error"}`. A user message may hold images and PDFs, `{"type": "image" or "document", "source": {"type": "base64", "media_type", "data"}}`, and a `tool_result` may hold the same in `files`. Other block types are kept and sent back as received, so skip the ones you do not know.

If `stream` is true, send the reply in pieces as it arrives, as notifications: `{"method": "delta", "params": {"requestId": <id of the complete request>, "kind": "text", "text": "..."}}`. Use kind `thinking` for reasoning, only when `thinking` is true. Still return the whole reply. Give a provider plugin a long `timeout_ms`.

| Hook | Payload | Use it for |
|---|---|---|
| `before_model` | `system`, `messages`, `context_window`, `context_tokens` (both 0 if unknown; read only) | Compaction, memory, injected context. Affects this call only |
| `before_tool` | `tool`, `input` | Permissions, rewriting input |
| `after_tool` | `tool`, `input`, `result` | Redaction, trimming |

`ask` works only in `before_tool`.

## Requests a plugin can make

While answering a hook or a tool call, a plugin (not an MCP server) may ask omega to use the model. Send a request with your own `id`, and `requestId` set to the id of the request you are answering. The reply is `{"text": ...}`, or an error.

| Request | Params | Does |
|---|---|---|
| `model/complete` | `requestId`, `system`, `prompt` | One reply, with no tools |
| `agent/run` | `requestId`, `prompt`, and optionally `system`, `tools`, `model`, `background`, `worktree` | Runs a subagent and returns its last reply. `system` adds to its instructions, `tools` lists the only ones it gets, `model` is another of the same provider. With `background`, returns at once with a task id. With `worktree`, it changes a git worktree of its own, and the reply says where the patch is |
| `user/ask` | `requestId`, `question`, `options`, `multiple` | Asks the user and returns their answer; an error if there is none, or nobody to ask |
| `agent/output` | `requestId`, `id`, `wait` (seconds) | A background subagent's last reply, or that it is still running |

Model replies and subagents count against the user's budget. The time they take counts against your `timeout_ms`. The Python helper has `call.complete()`, `call.agent()`, `call.task_output()` and `call.ask()`.

## Notifications, no reply

**`event`** `{"name", "data"}`: `model_end`, `tool_end`, `run_end`. Data has `trace_id`, `span_id`, `parent_id`, `start_ns`, `end_ns` and details.

**`notifications/cancelled`** `{"requestId"}`: the user stopped that request.
