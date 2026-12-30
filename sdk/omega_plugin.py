"""Tiny SDK for writing omega plugins in Python (standard library only).

    from omega_plugin import Plugin
    p = Plugin()

    @p.tool("greet", "Say hello.", {"name": {"type": "string"}}, required=["name"])
    def greet(args, call):
        return "Hello " + args["name"]

    @p.hook("before_tool")
    def check(payload): return {"action": "continue"}

    @p.command("hello", "Say hello to the user.")
    def hello(args): return "Hello, " + args

    @p.on("run_end")
    def done(data): ...

    @p.provider("echo", "A model provider.")      # see PROTOCOL.md
    def complete(params, call):
        call.delta("Hi")                          # optional streaming
        return {"content": [{"type": "text", "text": "Hi"}], "stop": "end_turn"}

A command may return a string, or a dict with "output" and optionally "quit",
"prompt" (replaces this plugin's system prompt) and "options" (shown as a menu).

A tool, or a hook taking (payload, call), can use the user's model while it
runs: call.complete(system, prompt) is one reply, and call.agent(prompt) a
subagent with the user's tools. Both count against the budget.

    p.run()
"""
import base64
import inspect
import itertools
import json
import os
import signal
import sys
import threading
import traceback


class Blocks(list):
    """A tool result of content blocks, such as text() and file()."""

    def text(self, text):
        self.append({"type": "text", "text": text})
        return self

    def file(self, data, pdf=False):
        """An image (PNG, JPEG, GIF, WebP) or a PDF, as bytes."""
        self.append({"type": "document" if pdf else "image", "data": base64.b64encode(data).decode()})
        return self


class ToolError(Exception):
    """Raise for an expected failure: the model sees just the message."""


class Call:
    """Lets a long-running tool react when the user cancels."""

    def delta(self, text, kind="text"):
        """Stream part of a model reply; kind is "text" or "thinking"."""
        if self._send:
            self._send(text, kind)

    def complete(self, system, prompt):
        """One reply from the model omega is using, with no tools."""
        return self._ask("model/complete", {"system": system, "prompt": prompt})["text"]

    def agent(self, prompt, system="", tools=None, model="", background=False, worktree=False):
        """Run a subagent on the task and return its last reply. system adds to
        its instructions, tools limits what it gets, and model picks another of
        the same provider. With background, return at once with a task id."""
        return self._ask("agent/run", {"prompt": prompt, "system": system, "tools": tools or [],
                                       "model": model, "background": background, "worktree": worktree})["text"]

    def ask(self, question, options=(), multiple=False):
        """Ask the user, offering options; returns what they chose or typed."""
        return self._ask("user/ask", {"question": question, "options": list(options), "multiple": multiple})["text"]

    def task_output(self, id, wait=0):
        """The answer of a background agent, waiting up to wait seconds."""
        return self._ask("agent/output", {"id": id, "wait": wait})["text"]

    def __init__(self):
        self._ask = None
        self._send = None
        self.cancelled = threading.Event()
        self._callbacks = []
        self._lock = threading.Lock()

    def on_cancel(self, fn):
        with self._lock:
            if not self.cancelled.is_set():
                self._callbacks.append(fn)
                return
        fn()

    def cancel(self):
        with self._lock:
            self.cancelled.set()
            callbacks, self._callbacks = self._callbacks, []
        for fn in callbacks:
            try:
                fn()
            except Exception:
                traceback.print_exc()


class Plugin:
    def __init__(self, prompt=""):
        self.prompt = prompt
        self._tools, self._specs, self._hooks, self._events, self._commands = {}, [], {}, {}, {}
        self._calls = {}
        self._providers, self._provider_specs = {}, []
        self._lock = threading.Lock()
        self._waiting = {}  # our requests to omega, by id
        self._ids = itertools.count(1)

    def tool(self, name, description, properties=None, required=(), parallel=False, agent=False):
        """parallel: it only reads, so it may run beside others. agent: it
        starts subagents, which therefore do not get it."""
        def wrap(fn):
            self._tools[name] = fn
            self._specs.append({"name": name, "description": description, "inputSchema": {
                "type": "object", "properties": properties or {}, "required": list(required)},
                **({"parallel": True} if parallel else {}), **({"agent": True} if agent else {})})
            self._required = getattr(self, "_required", {})
            self._required[name] = list(required)
            return fn
        return wrap

    def provider(self, name, description="", models=()):
        def wrap(fn):
            self._providers[name] = (fn, list(models))
            self._provider_specs.append({"name": name, "description": description})
            return fn
        return wrap

    def hook(self, name):
        return lambda fn: self._hooks.setdefault(name, fn)

    def on(self, name):
        return lambda fn: self._events.setdefault(name, fn)

    def command(self, name, description=""):
        def wrap(fn):
            self._commands[name] = {"fn": fn, "description": description}
            return fn
        return wrap

    def run(self):
        # stdout carries the protocol, so send stray print() calls to the log.
        self._out = os.fdopen(os.dup(1), "w", encoding="utf-8", newline="\n")
        os.dup2(2, 1)
        sys.stdout = sys.stderr
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        stdin = os.fdopen(os.dup(0), "r", encoding="utf-8")
        for line in stdin:
            try:
                msg = json.loads(line)
            except ValueError:
                continue
            method, params = msg.get("method"), msg.get("params") or {}
            if "id" in msg and method is None:  # omega's answer to a request of ours
                with self._lock:
                    waiting = self._waiting.pop(msg["id"], None)
                if waiting:
                    waiting[1].update(msg)
                    waiting[0].set()
            elif "id" in msg:
                call = Call()
                call._ask = lambda name, args, id_=msg["id"]: self._request(name, {**args, "requestId": id_})
                call._send = lambda text, kind, id_=msg["id"]: self._write(
                    {"jsonrpc": "2.0", "method": "delta", "params": {"requestId": id_, "kind": kind, "text": text}})
                with self._lock:
                    self._calls[msg["id"]] = call
                threading.Thread(target=self._answer, args=(msg["id"], method, params, call), daemon=True).start()
            elif method == "event":
                try:
                    self._events[params["name"]](params["data"])
                except Exception:
                    traceback.print_exc()
            elif method == "notifications/cancelled":
                with self._lock:
                    call = self._calls.get(params.get("requestId"))
                if call:
                    call.cancel()
        with self._lock:  # omega is closing
            open_calls = list(self._calls.values())
            for event, _ in self._waiting.values():
                event.set()
        for call in open_calls:
            call.cancel()

    def _request(self, method, params):
        event, reply = threading.Event(), {}
        with self._lock:
            id_ = f"p{next(self._ids)}"
            self._waiting[id_] = (event, reply)
        self._write({"jsonrpc": "2.0", "id": id_, "method": method, "params": params})
        event.wait()
        if "result" not in reply:
            raise ToolError(reply.get("error", {}).get("message", "omega closed"))
        return reply["result"]

    def _answer(self, id_, method, params, call):
        reply = {"jsonrpc": "2.0", "id": id_}
        try:
            reply["result"] = self._handle(method, params, call)
        except Exception as e:
            traceback.print_exc()
            reply["error"] = {"code": -32603, "message": f"{type(e).__name__}: {e}"}
        with self._lock:
            self._calls.pop(id_, None)
        self._write(reply)

    def _write(self, message):
        with self._lock:
            try:
                self._out.write(json.dumps(message) + "\n")
                self._out.flush()
            except OSError:
                pass

    def _handle(self, method, params, call):
        if method == "initialize":
            return {"tools": self._specs, "hooks": list(self._hooks),
                    "events": list(self._events), "prompt": self.prompt, "providers": self._provider_specs,
                    "commands": [{"name": n, "description": c["description"]} for n, c in self._commands.items()]}
        if method in ("check", "models", "complete"):
            fn, models = self._providers[params["provider"]]
            if method == "check":
                first = models[0] if models else "default"
                return {"model": params.get("model") or (first["id"] if isinstance(first, dict) else first)}
            if method == "models":
                return {"models": [m if isinstance(m, dict) else {"id": m} for m in models]}
            return fn(params, call)
        if method == "hook":
            fn = self._hooks[params["name"]]
            if len(inspect.signature(fn).parameters) > 1:
                return fn(params["payload"], call) or {}
            return fn(params["payload"]) or {}
        if method == "tools/call":
            name, args = params["name"], params.get("arguments") or {}
            missing = [k for k in self._required[name] if k not in args]
            if missing:
                return {"content": "missing input: " + ", ".join(missing), "isError": True}
            try:
                out = self._tools[name](args, call)
            except (ToolError, OSError, UnicodeError) as e:
                return {"content": str(e) or type(e).__name__, "isError": True}
            return {"content": out if isinstance(out, (str, Blocks)) else json.dumps(out, indent=2), "isError": False}
        if method == "command":
            name, args = params["name"], params.get("args") or ""
            if name not in self._commands:
                return {"output": "unknown command: " + name, "quit": False}
            fn = self._commands[name]["fn"]
            try:
                out = fn(args)
                if isinstance(out, dict):
                    return out
                if isinstance(out, tuple):
                    return {"output": str(out[0]), "quit": bool(out[1])}
                return {"output": str(out), "quit": False}
            except Exception as e:
                traceback.print_exc()
                return {"output": f"{type(e).__name__}: {e}", "quit": False}
        raise ValueError("unknown method " + str(method))
