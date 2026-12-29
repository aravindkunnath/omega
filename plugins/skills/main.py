"""Skills: markdown guides in library/, loaded only when needed.
The first line of each is "description: when to use it"."""
import os
from omega_plugin import Plugin, ToolError

# Standard skills, then yours, then the project's (omega runs in the project).
# A later folder cannot replace a skill of the same name.
FOLDERS = [os.path.join(os.path.dirname(os.path.abspath(__file__)), "library"),
           os.path.expanduser("~/.omega/skills"),
           os.path.abspath(".omega/skills")]
skills = {}
for folder in FOLDERS:
    for f in sorted(os.listdir(folder)) if os.path.isdir(folder) else []:
        if f.endswith(".md") and f[:-3] not in skills:
            with open(os.path.join(folder, f), encoding="utf-8") as fh:
                head, _, body = fh.read().partition("\n")
            skills[f[:-3]] = (head.removeprefix("description:").strip(), body.strip())

p = Plugin(prompt="Skills are guides for certain kinds of work. When one fits the task, call load_skill before you start:\n"
           + "\n".join(f"- {k}: {d}" for k, (d, _) in skills.items()))


@p.tool("load_skill", "Load a skill's instructions.", {"name": {"type": "string", "enum": list(skills)}}, ["name"])
def load_skill(args, call):
    if args["name"] not in skills:
        raise ToolError("no such skill. Available: " + ", ".join(skills))
    return skills[args["name"]][1]


p.run()
