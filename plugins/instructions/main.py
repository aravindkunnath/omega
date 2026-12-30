"""Project instructions: AGENTS.md in the folder omega works in."""
import os

from omega_plugin import Plugin

LIMIT = 40_000
prompt = ""
try:
    with open("AGENTS.md", encoding="utf-8", errors="replace") as f:
        text = f.read(LIMIT + 1)
    if len(text) > LIMIT:
        text = text[:LIMIT] + "\n[cut: read the file for the rest]"
    if text.strip():
        prompt = ("The project's instructions, from AGENTS.md in the working directory. Follow them "
                  "for work in this project, unless the user says otherwise.\n\n" + text.strip())
except FileNotFoundError:
    pass

Plugin(prompt=prompt).run()
