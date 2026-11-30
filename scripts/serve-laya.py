#!/usr/bin/env python3
"""
MyHarness System-1 Decision Router Sidecar (powered by Laya / ModernBERT-large).

Evaluates every incoming prompt in a single non-autoregressive forward pass (~35ms,
<1 GB RAM, $0 local) using typed System-1 primitives (Choice + Noul) — zero text
generation, zero JSON hallucination.

Install:
    uv pip install laya   # or: pip install -U laya

Run:
    python3 scripts/serve-laya.py --port 8081

MyHarness automatically detects http://127.0.0.1:8081 (or MYHARNESS_ROUTER_URL)
and routes every prompt via this model before touching any paid cloud LLM.
"""

import argparse
import json
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

try:
    from laya import Router as LayaRouter
except ImportError:
    print(
        "ERROR: 'laya' is not installed. Install with:\n"
        "  pip install -U laya   (or: uv pip install laya)\n"
        "See https://huggingface.co/convaiinnovations/laya",
        file=sys.stderr,
    )
    sys.exit(1)


ROUTING_QUESTIONS = {
    "tier": {
        "type": "choice",
        "instructions": (
            "Select the cheapest model tier that can reliably solve this software engineering task: "
            "'local' for simple repo Q&A, explanations, greetings, single-file lookups, or tiny edits; "
            "'cheap-api' for moderate 1-3 file changes, code reviews, or document analysis; "
            "'frontier' for complex multi-file architecture, subtle concurrency/security bugs, or deep refactors."
        ),
        "options": ["local", "cheap-api", "frontier"],
    },
    "read_only": {
        "type": "noul",
        "instructions": (
            "The user is asking a read-only question, review, summary, or explanation "
            "and does NOT require modifying repository files or running heavy build/test suites."
        ),
    },
    "effort": {
        "type": "choice",
        "instructions": (
            "Select the reasoning effort needed: 'low' for quick answers, summaries, or trivial lookups; "
            "'medium' for standard coding/debugging tasks; "
            "'high' for hard multi-step debugging, proofs, or architectural design."
        ),
        "options": ["low", "medium", "high"],
    },
}


def extract_choice(pred, default):
    """Handle both raw string and structured dict outputs across Laya versions."""
    if isinstance(pred, dict):
        val = pred.get("value") or pred.get("choice") or pred.get("label") or default
        conf = float(pred.get("confidence", pred.get("probability", 0.0)) or 0.0)
        return str(val), conf
    if isinstance(pred, str) and pred:
        return pred, 1.0
    return default, 0.0


def extract_bool(pred, default=False):
    if isinstance(pred, dict):
        if "value" in pred and isinstance(pred["value"], bool):
            return pred["value"], float(pred.get("probability", pred.get("confidence", 0.5)) or 0.5)
        prob = float(pred.get("probability", pred.get("score", 0.0)) or 0.0)
        return prob >= 0.5, prob
    if isinstance(pred, bool):
        return pred, 1.0
    if isinstance(pred, (int, float)):
        return float(pred) >= 0.5, float(pred)
    return default, 0.0


def make_handler(laya_router):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, fmt, *args):
            # Keep server output concise.
            return

        def _send_json(self, status, payload):
            raw = json.dumps(payload).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self):
            if self.path == "/health":
                self._send_json(200, {"status": "ok", "model": "laya-modernbert"})
                return
            self._send_json(404, {"error": "not found"})

        def do_POST(self):
            if self.path != "/route":
                self._send_json(404, {"error": "not found"})
                return
            try:
                length = int(self.headers.get("Content-Length", "0"))
                body = json.loads(self.rfile.read(length) or b"{}")
                prompt = str(body.get("prompt", "")).strip()
                if not prompt:
                    self._send_json(400, {"error": "prompt is required"})
                    return

                t0 = time.perf_counter()
                state = {
                    "prompt": prompt,
                    "has_attachments": bool(body.get("has_attachments", False)),
                    "mode": str(body.get("mode", "code")),
                }
                preds = laya_router.predict(state, ROUTING_QUESTIONS)
                elapsed_ms = (time.perf_counter() - t0) * 1000.0

                tier, tier_conf = extract_choice(preds.get("tier"), "cheap-api")
                read_only, ro_prob = extract_bool(preds.get("read_only"), False)
                effort, _ = extract_choice(preds.get("effort"), "low" if read_only else "medium")

                self._send_json(
                    200,
                    {
                        "tier": tier,
                        "read_only": read_only,
                        "effort": effort,
                        "confidence": round(tier_conf, 3),
                        "read_only_prob": round(ro_prob, 3),
                        "model": "laya",
                        "latency_ms": round(elapsed_ms, 1),
                        "reason": f"laya({tier}, read_only={read_only}, effort={effort}, {elapsed_ms:.0f}ms)",
                    },
                )
            except Exception as exc:
                self._send_json(500, {"error": str(exc)})

    return Handler


def main():
    ap = argparse.ArgumentParser(description="MyHarness Laya System-1 Decision Router")
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=8081)
    args = ap.parse_args()

    print("Loading Laya System-1 Decision Model (ModernBERT-large)...", flush=True)
    router = LayaRouter(preload=True)
    srv = ThreadingHTTPServer((args.host, args.port), make_handler(router))
    print(f"MyHarness Laya Router ready on http://{args.host}:{args.port} (POST /route, GET /health)", flush=True)
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
