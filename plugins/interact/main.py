"""Lets the model keep a task list you can see, and ask you to choose."""
from omega_plugin import Plugin, ToolError

MARKS = {"pending": "[ ]", "in_progress": "[~]", "done": "[x]"}
p = Plugin(prompt="For work of three steps or more, keep a task list with todo_write and update it as you go. "
           "When a decision is the user's to make and you cannot settle it yourself, ask with ask_user.")
todos = []


def render():
    return "\n".join(f"{MARKS[t['status']]} {t['task']}" for t in todos)


@p.tool("todo_write", "Replace your task list, which the user sees. Send the whole list each time.",
        {"todos": {"type": "array", "items": {"type": "object", "required": ["task", "status"], "properties": {
            "task": {"type": "string"}, "status": {"type": "string", "enum": list(MARKS)}}}}},
        ["todos"], parallel=True, agent=True)
def todo_write(args, call):
    new = args["todos"]
    if not isinstance(new, list) or not all(
            isinstance(t, dict) and t.get("status") in MARKS and t.get("task") for t in new):
        raise ToolError("each entry needs a task and a status of " + ", ".join(MARKS))
    todos[:] = [{"task": " ".join(str(t["task"]).split()), "status": t["status"]} for t in new]
    return "task list updated:\n" + render()


@p.hook("after_tool")
def show(payload):
    if payload["tool"] == "todo_write" and not payload["result"].get("isError"):
        return {"message": "tasks\n" + render()}
    return {}


@p.command("todos", "Show the task list")
def show_todos(args):
    return render() or "no tasks"


@p.tool("ask_user", "Ask the user a question and wait for the answer. Offer two to six short options; "
        "they can also type their own.",
        {"question": {"type": "string"}, "options": {"type": "array", "items": {"type": "string"}},
         "multiple": {"type": "boolean", "description": "Any number of options may be picked."}},
        ["question", "options"], parallel=True, agent=True)
def ask_user(args, call):
    return "The user answered: " + call.ask(args["question"], [str(o) for o in args["options"]],
                                             bool(args.get("multiple")))


p.run()
