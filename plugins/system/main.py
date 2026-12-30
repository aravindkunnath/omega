"""Files and shell commands on this machine."""
import os
from omega_plugin import Blocks, Plugin, ToolError

import fnmatch
import platform
import re
import signal
import subprocess
import tempfile
import threading
import time

LIMIT = 30000
p = Plugin(prompt="Operating system: " + platform.platform())


def clip(s):
    if len(s) <= LIMIT:
        return s
    half = LIMIT // 2
    return s[:half] + f"\n... [{len(s) - LIMIT} characters left out] ...\n" + s[-half:]


class Job:
    """One command and its output. A file rather than a pipe: a child that keeps
    the output open then cannot hang anything."""

    def __init__(self, command):
        self.command = command
        self.out = tempfile.TemporaryFile()
        group = {"start_new_session": True} if os.name == "posix" else {}
        self.proc = subprocess.Popen(command, shell=True, stdin=subprocess.DEVNULL,
                                     stdout=self.out, stderr=subprocess.STDOUT, **group)
        self.read = 0  # bytes of the output already handed over
        self.told = False  # the model knows that it has ended

    def kill(self):
        try:
            if os.name == "posix":
                os.killpg(self.proc.pid, signal.SIGKILL)
            else:
                self.proc.kill()
        except (ProcessLookupError, PermissionError):
            pass

    def output(self, start=0):
        """The output from byte start on, keeping both ends of a huge log."""
        # pread, where there is one, leaves the position the command writes at.
        size = os.fstat(self.out.fileno()).st_size

        def read(n, at):
            if hasattr(os, "pread"):
                return os.pread(self.out.fileno(), n, at)
            self.out.seek(at)
            return self.out.read(n)

        if size - start > 4_000_000:
            data = read(2_000_000, start) + b"\n...\n" + read(2_000_000, size - 2_000_000)
        else:
            data = read(size - start, start)
        return clip(data.decode("utf-8", "replace")), size


jobs = {}  # id -> Job, the background ones
jobs_lock = threading.Lock()


@p.tool("run_command", "Run a shell command in the working directory. Returns its output and exit code. "
        "With background, it returns an id at once and keeps running, with no time limit: for servers, "
        "watchers and long builds. Read it with command_output.",
        {"command": {"type": "string"},
         "timeout": {"type": "integer", "description": "Seconds, 1 to 600. Default 120."},
         "background": {"type": "boolean"}}, ["command"])
def run_command(args, call):
    job = Job(args["command"])
    if args.get("background"):
        with jobs_lock:
            id_ = f"cmd{len(jobs) + 1}"
            jobs[id_] = job
        return f"started in the background as {id_}"
    timeout = max(1, min(int(args.get("timeout", 120)), 600))
    call.on_cancel(job.kill)
    try:
        job.proc.wait(timeout)
        status = f"exit code {job.proc.returncode}"
    except subprocess.TimeoutExpired:
        job.kill()
        job.proc.wait()
        status = f"killed after {timeout}s"
    text = job.output()[0] + f"\n[{status}]"
    job.out.close()
    if status != "exit code 0":
        raise ToolError(text)
    return text


def find(id_):
    job = jobs.get(id_)
    if not job:
        raise ToolError("no background command " + id_)
    return job


def state(job):
    code = job.proc.poll()
    return "running" if code is None else f"exit code {code}"


@p.tool("command_output", "What a background command has printed since the last call, and whether it still runs.",
        {"id": {"type": "string"},
         "wait": {"type": "integer", "description": "Seconds to wait for it to end first, up to 600."}},
        ["id"], parallel=True)
def command_output(args, call):
    job = find(args["id"])
    end = time.monotonic() + max(0, min(int(args.get("wait", 0)), 600))
    while job.proc.poll() is None and time.monotonic() < end and not call.cancelled.is_set():
        call.cancelled.wait(0.2)
    status = state(job)  # before reading, so an ended command is read to its end
    with jobs_lock:
        text, job.read = job.output(job.read)
        job.told = job.told or status != "running"
    return f"{text}\n[{status}]"


@p.tool("kill_command", "Stop a background command and everything it started.", {"id": {"type": "string"}}, ["id"])
def kill_command(args, call):
    job = find(args["id"])
    job.kill()
    job.proc.wait()
    job.told = True
    return "stopped " + args["id"]


@p.hook("after_tool")
def ended(payload):
    """Tells the model, with its next result, of commands that have ended."""
    with jobs_lock:
        done = [(i, j) for i, j in jobs.items() if not j.told and j.proc.poll() is not None]
        for _, job in done:
            job.told = True
    if not done or not payload.get("result"):
        return {}
    notes = "".join(f"\n[background command {i} ended with {state(j)}; see command_output]" for i, j in done)
    payload["result"]["content"] += notes
    return {"payload": payload}


@p.command("jobs", "List background commands")
def list_jobs(args):
    return "\n".join(f"{i}  {state(j):<13} {j.command[:70]}" for i, j in jobs.items()) or "no background commands"


SKIP = {".git", "node_modules", "__pycache__", ".venv"}
# As the permission rules have it: these are not to be read by the way.
SECRET = re.compile(r"^(\.ssh|\.aws|\.gnupg|\.env(?!\.example).*|id_rsa.*|id_ed25519.*)$")


@p.tool("search_files", "Search file contents by regular expression, or list files by name. Skips .git, "
        "node_modules, links, binary files and files holding credentials.",
        {"pattern": {"type": "string", "description": "Regular expression. Leave out to list files."},
         "path": {"type": "string", "description": "Folder or file. Default: the working directory."},
         "glob": {"type": "string", "description": "Only files whose name or path matches, such as *.go"}},
        parallel=True)
def search_files(args, call):
    try:
        pattern = re.compile(args["pattern"]) if args.get("pattern") else None
    except re.error as e:
        raise ToolError(f"bad pattern: {e}")
    root, glob = args.get("path") or ".", args.get("glob")
    if not os.path.exists(root):
        raise ToolError("no such file or folder: " + root)

    def files():
        if os.path.isfile(root):
            yield root
            return
        for at, dirs, names in os.walk(root):
            dirs[:] = sorted(d for d in dirs if d not in SKIP and not SECRET.match(d))
            for name in sorted(names):
                path = os.path.normpath(os.path.join(at, name))
                if not SECRET.match(name) and not os.path.islink(path) and os.path.isfile(path):
                    yield path

    found = []
    for path in files():
        if call.cancelled.is_set() or len(found) > 200:
            break
        if glob and not (fnmatch.fnmatch(os.path.basename(path), glob) or fnmatch.fnmatch(path, glob)):
            continue
        if not pattern:
            found.append(path)
            continue
        try:
            if os.path.getsize(path) > 2_000_000:
                continue
            with open(path, "rb") as f:
                data = f.read()
        except OSError:
            continue
        if b"\0" not in data:
            found += [f"{path}:{n}: {line[:300]}" for n, line in
                      enumerate(data.decode("utf-8", "replace").split("\n"), 1) if pattern.search(line)]
    more = "\n[more matches: narrow the search]" if len(found) > 200 else ""
    return clip("\n".join(found[:200]) or "no matches") + more


@p.tool("read_file", "Read a text file, with line numbers, or look at an image or PDF.",
        {"path": {"type": "string"}, "offset": {"type": "integer", "description": "First line, from 1."},
         "limit": {"type": "integer", "description": "Number of lines. Default 1000."}}, ["path"], parallel=True)
def read_file(args, call):
    with open(args["path"], "rb") as f:
        head = f.read(12)
    pdf = head.startswith(b"%PDF-")
    if pdf or head.startswith((b"\x89PNG\r\n\x1a\n", b"\xff\xd8\xff", b"GIF87a", b"GIF89a")) or (
            head[:4] == b"RIFF" and head[8:] == b"WEBP"):
        if os.path.getsize(args["path"]) > 20 << 20:
            raise ToolError("too large to look at")
        with open(args["path"], "rb") as f:
            return Blocks().text(args["path"]).file(f.read(), pdf)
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
for job in jobs.values():  # omega is closing
    job.kill()
