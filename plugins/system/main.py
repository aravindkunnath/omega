"""Files and shell commands on this machine."""
import os
from omega_plugin import Plugin, ToolError

import platform
import signal
import subprocess
import tempfile

LIMIT = 30000
p = Plugin(prompt="Operating system: " + platform.platform())


def clip(s):
    if len(s) <= LIMIT:
        return s
    half = LIMIT // 2
    return s[:half] + f"\n... [{len(s) - LIMIT} characters left out] ...\n" + s[-half:]


@p.tool("run_command", "Run a shell command in the working directory. Returns its output and exit code.",
        {"command": {"type": "string"},
         "timeout": {"type": "integer", "description": "Seconds, 1 to 600. Default 120."}}, ["command"])
def run_command(args, call):
    timeout = max(1, min(int(args.get("timeout", 120)), 600))
    # A file rather than a pipe: a background child that keeps the output open
    # then cannot hang the call.
    with tempfile.TemporaryFile() as out:
        group = {"start_new_session": True} if os.name == "posix" else {}
        proc = subprocess.Popen(args["command"], shell=True, stdin=subprocess.DEVNULL,
                                stdout=out, stderr=subprocess.STDOUT, **group)

        def kill():
            try:
                if os.name == "posix":
                    os.killpg(proc.pid, signal.SIGKILL)
                else:
                    proc.kill()
            except ProcessLookupError:
                pass

        call.on_cancel(kill)
        try:
            proc.wait(timeout)
            status = f"exit code {proc.returncode}"
        except subprocess.TimeoutExpired:
            kill()
            proc.wait()
            status = f"killed after {timeout}s"
        size = out.seek(0, 2)
        out.seek(0)
        if size > 4_000_000:  # keep both ends of a huge log
            head = out.read(2_000_000)
            out.seek(-2_000_000, 2)
            data = head + b"\n...\n" + out.read()
        else:
            data = out.read()
    text = clip(data.decode("utf-8", "replace")) + f"\n[{status}]"
    if status != "exit code 0":
        raise ToolError(text)
    return text


@p.tool("read_file", "Read a text file, with line numbers.",
        {"path": {"type": "string"}, "offset": {"type": "integer", "description": "First line, from 1."},
         "limit": {"type": "integer", "description": "Number of lines. Default 1000."}}, ["path"], parallel=True)
def read_file(args, call):
    start = max(1, int(args.get("offset", 1)))
    limit = max(1, int(args.get("limit", 1000)))
    with open(args["path"], encoding="utf-8") as f:
        lines = f.read().split("\n")
    part = lines[start - 1:start - 1 + limit]
    text = "\n".join(f"{i}\t{line}" for i, line in enumerate(part, start))
    left = len(lines) - (start - 1 + len(part))
    return clip(text) + (f"\n[{left} more lines]" if left > 0 else "")


@p.tool("write_file", "Create a file or replace all of it. Makes parent folders.",
        {"path": {"type": "string"}, "content": {"type": "string"}}, ["path", "content"])
def write_file(args, call):
    os.makedirs(os.path.dirname(os.path.abspath(args["path"])), exist_ok=True)
    with open(args["path"], "w", encoding="utf-8", newline="") as f:
        f.write(args["content"])
    return f"wrote {len(args['content'])} characters to {args['path']}"


@p.tool("edit_file", "Replace one exact piece of text in a file. old must appear exactly once.",
        {"path": {"type": "string"}, "old": {"type": "string"}, "new": {"type": "string"}}, ["path", "old", "new"])
def edit_file(args, call):
    with open(args["path"], encoding="utf-8", newline="") as f:
        text = f.read()
    n = text.count(args["old"]) if args["old"] else 0
    if n != 1:
        raise ToolError(f"old must appear exactly once, found {n}")
    with open(args["path"], "w", encoding="utf-8", newline="") as f:
        f.write(text.replace(args["old"], args["new"]))
    return "edited " + args["path"]


p.run()
