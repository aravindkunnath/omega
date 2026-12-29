"""Decides which tool calls run, ask you first, or are blocked. Edit rules.json.

Order: deny, then ask, then allow. Anything not listed asks.
This is a seat belt, not a sandbox: text patterns can be worked around."""
import os
from omega_plugin import Plugin, ToolError

import json
import re

with open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "rules.json"), encoding="utf-8") as f:
    RULES = json.load(f)
for group in ("deny", "ask", "allow"):
    for r in RULES[group]:
        r["_tool"], r["_input"] = re.compile(r["tool"]), re.compile(r.get("input", ""))
p = Plugin()


def strings(v):
    if isinstance(v, dict):
        return [s for x in v.values() for s in strings(x)]
    if isinstance(v, list):
        return [s for x in v for s in strings(x)]
    return [str(v)]


@p.hook("before_tool")
def before_tool(payload):
    whole = "\n".join(strings(payload["input"]))
    for group, action in (("deny", "block"), ("ask", "ask"), ("allow", "continue")):
        for r in RULES[group]:
            # "field" limits a rule to one input, such as path.
            text = str(payload["input"].get(r["field"], "")) if "field" in r else whole
            if r["_tool"].fullmatch(payload["tool"]) and r["_input"].search(text):
                return {"action": action, "reason": r.get("reason", "rule in rules.json")}
    return {"action": "ask", "reason": "no rule for this tool"}


p.run()
