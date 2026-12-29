// A whole plugin with no SDK, to show how small the protocol is.
const rl = require("readline").createInterface({ input: process.stdin });
const reply = (id, result) => console.log(JSON.stringify({ jsonrpc: "2.0", id, result }));

rl.on("line", (line) => {
  const { id, method, params } = JSON.parse(line);
  if (method === "initialize")
    reply(id, {
      tools: [{
        name: "hello",
        description: "Greet someone.",
        inputSchema: { type: "object", properties: { name: { type: "string" } }, required: ["name"] },
      }],
      commands: [{ name: "hello", description: "Say hello from the Node plugin" }],
    });
  else if (method === "tools/call") reply(id, { content: `Hello ${params.arguments.name}, from Node`, isError: false });
  else if (method === "command") reply(id, { output: `Hello from the Node plugin (${params.args || "no args"})`, quit: false });
});
