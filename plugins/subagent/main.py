"""Subagents: hand a task to a fresh conversation with the same model, tools and
permissions. Only its final answer comes back, which keeps this one short."""
from omega_plugin import Plugin, ToolError

p = Plugin()


@p.tool("task", "Give a self-contained task to a subagent, such as a search through many files or a question "
        "that needs much reading. It starts with no knowledge of this conversation, so say what to do, where, "
        "and what to report back. Several task calls in one reply run at the same time: do not give two of "
        "them the same files to change.",
        {"prompt": {"type": "string", "description": "The whole task."}}, ["prompt"], parallel=True, agent=True)
def task(args, call):
    answer = call.agent(args["prompt"])
    if not answer:
        raise ToolError("the subagent finished without an answer")
    return answer


p.run()
