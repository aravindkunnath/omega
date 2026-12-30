"""Subagents: hand a task to a fresh conversation with the same guards. Only its
final answer comes back, which keeps this one short.

An agent type is a markdown file, as Claude Code has them:

    ---
    name: reviewer
    description: when to use it
    tools: read_file, search_files    (optional: the only tools it gets)
    model: a-model-name               (optional: of the same provider)
    isolation: worktree               (optional: always in a git worktree)
    ---
    Instructions added to its system prompt."""
import os
from omega_plugin import Plugin, ToolError

# Standard types, then yours, then the project's (omega runs in the project).
# A later folder cannot replace a type of the same name.
FOLDERS = [os.path.join(os.path.dirname(os.path.abspath(__file__)), "library"),
           os.path.expanduser("~/.omega/agents"),
           os.path.abspath(".omega/agents")]


def parse(path):
    with open(path, encoding="utf-8-sig", errors="replace") as f:
        text = f.read().replace("\r\n", "\n")
    head, end, body = text.removeprefix("---\n").partition("\n---")
    if not text.startswith("---\n") or not end:
        return {}, text.strip()
    fields = dict((k.strip(), v.strip().strip("\"'")) for k, colon, v in
                  (line.partition(":") for line in head.split("\n")) if colon)
    return fields, body.partition("\n")[2].strip()


types = {}
for folder in FOLDERS:
    for f in sorted(os.listdir(folder)) if os.path.isdir(folder) else []:
        if f.endswith(".md") and os.path.isfile(os.path.join(folder, f)):
            fields, body = parse(os.path.join(folder, f))
            types.setdefault(fields.get("name") or f[:-3], (fields, body))

p = Plugin(prompt="Agent types for the task tool (leave \"agent\" out for a general one):\n"
           + "\n".join(f"- {k}: {d.get('description', '')}" for k, (d, _) in types.items()))


@p.tool("task", "Give a self-contained task to a subagent, such as a search through many files or a question "
        "that needs much reading. It starts with no knowledge of this conversation, so say what to do, where, "
        "and what to report back. Several task calls in one reply run at the same time: do not give two of "
        "them the same files to change. With background, you get an id at once and carry on; such an agent "
        "cannot ask the user, so only what is already permitted runs, and it stops if omega exits. With worktree, "
        "it changes a checkout of the last commit instead of your files, and you get a patch back.",
        {"prompt": {"type": "string", "description": "The whole task."},
         "agent": {"type": "string", "enum": list(types), "description": "The type of agent."},
         "background": {"type": "boolean"},
         "worktree": {"type": "boolean"}}, ["prompt"], parallel=True, agent=True)
def task(args, call):
    name = args.get("agent")
    if name and name not in types:
        raise ToolError("no such agent type. Available: " + ", ".join(types))
    fields, body = types[name] if name else ({}, "")
    tools = [t.strip() for t in fields.get("tools", "").split(",") if t.strip()]
    answer = call.agent(args["prompt"], body, tools, fields.get("model", ""), bool(args.get("background")),
                        bool(args.get("worktree")) or fields.get("isolation") == "worktree")
    if not answer:
        raise ToolError("the subagent finished without an answer")
    return answer


@p.tool("task_output", "The answer of a background task, waiting for it if asked to.",
        {"id": {"type": "string"}, "wait": {"type": "integer", "description": "Seconds to wait, up to 600."}},
        ["id"], parallel=True, agent=True)
def task_output(args, call):
    return call.task_output(args["id"], int(args.get("wait", 0)))


p.run()
