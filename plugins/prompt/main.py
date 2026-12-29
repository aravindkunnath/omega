"""The system prompt. Each file in prompts/ is one choice for /prompt; the first
line is its description."""
import os
from omega_plugin import Plugin

import time

DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), "prompts")


def read(path):
    with open(path, encoding="utf-8") as f:
        head, _, body = f.read().partition("\n")
    return head.removeprefix("description:").strip(), body.strip()


prompts = {f[:-3]: read(os.path.join(DIR, f)) for f in sorted(os.listdir(DIR)) if f.endswith(".md")}
current = "default"
custom = os.environ.get("OMEGA_SYSTEM_FILE")
if custom:  # -system, or "system" in your settings.json: the whole file is the prompt
    with open(custom, encoding="utf-8") as f:
        prompts["custom"] = (custom, f.read().strip())
    current = "custom"


def text():
    # Fixed when the plugin starts: see "preserved thinking" in thinking.go.
    return f"{prompts[current][1]}\n\nWorking directory: {os.getcwd()}\nDate: {time.strftime('%Y-%m-%d')}"


p = Plugin(prompt=text())


@p.command("prompt", "Pick the system prompt")
def prompt(args):
    global current
    if args:
        if args not in prompts:
            return f"no prompt named {args}. Available: {', '.join(prompts)}"
        current = args
        return {"output": "system prompt: " + args, "prompt": text()}
    return {"output": "\n".join(f"{'*' if k == current else ' '} {k}: {d}" for k, (d, _) in prompts.items()),
            "options": [{"value": k, "detail": d, "active": k == current} for k, (d, _) in prompts.items()]}


p.run()
