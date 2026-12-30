"""Skills: guides loaded only when needed. One is either a markdown file whose
first line is "description: when to use it", or a folder with a SKILL.md, as
Claude Code has them, beside any scripts and files it uses."""
import os
from omega_plugin import Plugin, ToolError

# Standard skills, then yours, then the project's (omega runs in the project).
# A later folder cannot replace a skill of the same name.
FOLDERS = [os.path.join(os.path.dirname(os.path.abspath(__file__)), "library"),
           os.path.expanduser("~/.omega/skills"),
           os.path.abspath(".omega/skills")]


def read(path):
    with open(path, encoding="utf-8-sig", errors="replace") as f:
        return f.read().replace("\r\n", "\n")


def frontmatter(text):
    """The "key: value" lines between --- at the top of a SKILL.md, and the
    rest. Indented lines continue the value above."""
    head, end, body = text.removeprefix("---\n").partition("\n---")
    if not text.startswith("---\n") or not end:
        return {}, text
    fields, key = {}, None
    for line in head.split("\n"):
        name, colon, value = line.partition(":")
        if line[:1] not in (" ", "\t") and colon:
            key = name.strip()
            value = value.strip()
            fields[key] = "" if value in (">", "|", ">-", "|-") else value.strip("\"'")
        elif key and line.strip():
            fields[key] = (fields[key] + " " + line.strip()).strip()
    return fields, body.partition("\n")[2]


skills = {}  # name -> (description, instructions)
for folder in FOLDERS:
    for f in sorted(os.listdir(folder)) if os.path.isdir(folder) else []:
        path = os.path.join(folder, f)
        manifest = os.path.join(path, "SKILL.md")
        if f.endswith(".md") and os.path.isfile(path):
            head, _, body = read(path).partition("\n")
            name, about, body = f[:-3], head.removeprefix("description:").strip(), body.strip()
        elif os.path.isfile(manifest):
            fields, body = frontmatter(read(manifest))
            name, about = fields.get("name") or f, fields.get("description", "")
            files = sorted(os.path.relpath(os.path.join(at, n), path)
                           for at, _, names in os.walk(path) for n in names
                           if not n.startswith(".") and n != "SKILL.md")
            body = f"This skill's folder is {path}. Paths in it start from there.\n"
            if files:
                body += "Its files: " + ", ".join(files[:100]) + "\n"
            body += "\n" + frontmatter(read(manifest))[1].strip()
        else:
            continue
        skills.setdefault(name, (about, body))

p = Plugin(prompt="Skills are guides for certain kinds of work. When one fits the task, call load_skill before you start:\n"
           + "\n".join(f"- {k}: {d}" for k, (d, _) in skills.items()))


@p.tool("load_skill", "Load a skill's instructions.", {"name": {"type": "string", "enum": list(skills)}}, ["name"],
        parallel=True)
def load_skill(args, call):
    if args["name"] not in skills:
        raise ToolError("no such skill. Available: " + ", ".join(skills))
    return skills[args["name"]][1]


p.run()
