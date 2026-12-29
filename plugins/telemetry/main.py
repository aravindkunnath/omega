"""One trace per prompt, with a span for each model call and tool call.

Always writes ~/.omega/traces.jsonl. Also sends OTLP/HTTP JSON when
OTEL_EXPORTER_OTLP_ENDPOINT is set. Records names, times and token counts,
never prompts, tool input or output."""
import os
from omega_plugin import Plugin, ToolError

import json
import urllib.parse
import urllib.request

p = Plugin()
spans = []

# OpenTelemetry's GenAI names are still marked Development. Keep them here.
OPS = {"run_end": "invoke_agent", "model_end": "chat", "tool_end": "execute_tool"}
ATTRS = {"provider": "gen_ai.provider.name", "model": "gen_ai.request.model",
         "input_tokens": "gen_ai.usage.input_tokens", "output_tokens": "gen_ai.usage.output_tokens",
         "tool": "gen_ai.tool.name", "stop": "omega.stop_reason", "outcome": "omega.tool.outcome"}


def attr(k, v):
    return {"key": k, "value": {"intValue": str(v)} if isinstance(v, int) else {"stringValue": str(v)}}


def record(event, d):
    with open(os.path.join(os.environ["OMEGA_STATE"], "traces.jsonl"), "a", encoding="utf-8") as f:
        f.write(json.dumps({"event": event, **d}) + "\n")
    op = OPS[event]
    label = d.get("tool") or d.get("model")
    span = {"traceId": d["trace_id"], "spanId": d["span_id"], "name": f"{op} {label}" if label else op,
            "kind": 3 if event == "model_end" else 1,
            "startTimeUnixNano": str(d["start_ns"]), "endTimeUnixNano": str(d["end_ns"]),
            "attributes": [attr("gen_ai.operation.name", op)] + [attr(ATTRS[k], d[k]) for k in ATTRS if k in d],
            "status": {"code": 2, "message": d["error"][:200]} if d.get("error") else {}}
    if d["parent_id"]:
        span["parentSpanId"] = d["parent_id"]
    spans.append(span)


@p.on("model_end")
def model_end(d):
    record("model_end", d)


@p.on("tool_end")
def tool_end(d):
    record("tool_end", d)


@p.on("run_end")
def run_end(d):
    record("run_end", d)
    batch = list(spans)
    spans.clear()
    base = os.environ.get("OTEL_EXPORTER_OTLP_ENDPOINT")
    if not base:
        return
    headers = {"Content-Type": "application/json"}
    for pair in filter(None, os.environ.get("OTEL_EXPORTER_OTLP_HEADERS", "").split(",")):
        k, _, v = pair.partition("=")
        headers[k.strip()] = urllib.parse.unquote(v.strip())
    body = {"resourceSpans": [{
        "resource": {"attributes": [attr("service.name", os.environ.get("OTEL_SERVICE_NAME", "omega"))]},
        "scopeSpans": [{"scope": {"name": "omega"}, "spans": batch}]}]}
    req = urllib.request.Request(base.rstrip("/") + "/v1/traces", json.dumps(body).encode(), headers)
    urllib.request.urlopen(req, timeout=4).close()


p.run()
