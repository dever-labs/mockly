#!/usr/bin/env python3
# A stand-in for the mockly binary in the driver's unit tests: it records how
# it was started (arguments, config, the mockly.lock it found next to the
# config, MOCKLY_REGISTRY_TOKEN_* variables) to record.json beside this
# script, optionally writes a new mockly.lock (the content of write-lock
# beside this script) the way `mockly start` does when it resolves packs,
# and serves the management API's /api/protocols until it is killed (or,
# with a hang file beside this script, never serves it). Each start appends
# its API port to attempts beside this script; with a port-conflicts file
# holding N, the first N starts fail the way mockly does when a port it was
# given is taken. With a log-requests file, every request logs over 128 KiB to
# stderr first, as mockly logs request-time errors there (more than a pipe
# holds, so a driver that never reads the pipe hangs the request).
import http.server
import json
import os
import sys
import time

here = os.path.dirname(os.path.abspath(__file__))
args = sys.argv[1:]
config = api_port = None
for i, a in enumerate(args):
    if a in ("--config", "-c"):
        config = args[i + 1]
    elif a.startswith("--config="):
        config = a.split("=", 1)[1]
    elif a == "--api-port":
        api_port = args[i + 1]
    elif a.startswith("--api-port="):
        api_port = a.split("=", 1)[1]
if api_port is None:
    # Fall back to the first "port:" under mockly.api in the config.
    with open(config) as f:
        lines = f.read().splitlines()
    for i, line in enumerate(lines):
        if line.strip() == "api:":
            for nxt in lines[i + 1:]:
                if nxt.strip().startswith("port:"):
                    api_port = nxt.split(":", 1)[1].strip()
                    break
            break

lock = os.path.join(os.path.dirname(os.path.abspath(config)), "mockly.lock")
with open(config) as f:
    config_text = f.read()
lock_before = None
if os.path.exists(lock):
    with open(lock) as f:
        lock_before = f.read()
record = {
    "args": args,
    "config": config_text,
    "lock_before": lock_before,
    "token_env": {k: v for k, v in os.environ.items() if k.startswith("MOCKLY_REGISTRY_TOKEN_")},
}
with open(os.path.join(here, "record.json"), "w") as f:
    json.dump(record, f)

write_lock = os.path.join(here, "write-lock")
if os.path.exists(write_lock):
    with open(write_lock) as src, open(lock, "w") as dst:
        dst.write(src.read())

attempts = os.path.join(here, "attempts")
previous = 0
if os.path.exists(attempts):
    with open(attempts) as f:
        previous = len(f.read().split())
with open(attempts, "a") as f:
    f.write(api_port + "\n")
conflicts = os.path.join(here, "port-conflicts")
if os.path.exists(conflicts):
    with open(conflicts) as f:
        if previous < int(f.read().strip() or 0):
            sys.stderr.write(
                "Error: http mock server listen :%s (listener default): "
                "listen tcp :%s: bind: address already in use\n" % (api_port, api_port)
            )
            sys.exit(1)

fail = os.path.join(here, "fail")
if os.path.exists(fail):
    with open(fail) as f:
        sys.stderr.write(f.read() + "\n")
    sys.exit(1)

if os.path.exists(os.path.join(here, "hang")):
    time.sleep(60)  # never ready: exercises the startup timeout


log_requests = os.path.exists(os.path.join(here, "log-requests"))


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if log_requests:
            sys.stderr.write("warn: a request-time error\n" * 5000)
            sys.stderr.flush()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b"[]")

    def log_message(self, *a):
        pass


http.server.HTTPServer(("127.0.0.1", int(api_port)), Handler).serve_forever()
