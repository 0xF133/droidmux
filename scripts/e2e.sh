#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
C2_PORT="${C2_PORT:-18080}"
TUN_PORT="${TUN_PORT:-18081}"
TUN_PUBLIC="${TUN_PUBLIC:-15555}"
ECHO_PORT="${ECHO_PORT:-19090}"

TMP="$(mktemp -d)"
PIDS=()

cleanup() {
  for pid in "${PIDS[@]:-}"; do
    kill "$pid" 2>/dev/null || true
  done
  wait 2>/dev/null || true
  rm -rf "$TMP"
}
trap cleanup EXIT

cd "$ROOT"

go build -trimpath -ldflags="-s -w" -o "$TMP/droidmux-server" ./server/cmd/server
go build -trimpath -ldflags="-s -w" -o "$TMP/droidmux-agent" ./agent/cmd/agent
go build -trimpath -ldflags="-s -w" -o "$TMP/droidmux-tunnel-server" ./server/cmd/tunnel
go build -trimpath -ldflags="-s -w" -o "$TMP/droidmux-tunnel" ./agent/cmd/tunnel

cat > "$TMP/echo.py" <<'PY'
import socket
import sys
import threading

port = int(sys.argv[1])
srv = socket.socket()
srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", port))
srv.listen(64)


def handle(conn):
    try:
        while True:
            data = conn.recv(65536)
            if not data:
                break
            conn.sendall(data)
    finally:
        conn.close()


while True:
    c, _ = srv.accept()
    threading.Thread(target=handle, args=(c,), daemon=True).start()
PY

python3 "$TMP/echo.py" "$ECHO_PORT" >"$TMP/echo.log" 2>&1 &
PIDS+=("$!")

"$TMP/droidmux-tunnel-server" -http "127.0.0.1:$TUN_PORT" -public "127.0.0.1:$TUN_PUBLIC" \
  -tunnel-id e2e-tunnel -token e2e-secret >"$TMP/tunnel-server.log" 2>&1 &
PIDS+=("$!")

cat > "$TMP/device-tokens.json" <<'JSON'
{"e2e-device":"e2e-device-token"}
JSON

"$TMP/droidmux-server" -addr "127.0.0.1:$C2_PORT" -psk e2e-psk -operator-token e2e-operator \
  -viewer-token e2e-viewer -device-tokens-file "$TMP/device-tokens.json" \
  -state-file "$TMP/state.json" >"$TMP/c2.log" 2>&1 &
PIDS+=("$!")

"$TMP/droidmux-agent" -url "ws://127.0.0.1:$C2_PORT/ws/device" -device-id e2e-device \
  -model e2e-model -android-version 14 -heartbeat 1s -psk e2e-psk \
  -device-token e2e-device-token \
  -tunnel-url "ws://127.0.0.1:$TUN_PORT/ws/tunnel" -tunnel-id e2e-tunnel \
  -tunnel-token e2e-secret -tunnel-target "127.0.0.1:$ECHO_PORT" >"$TMP/agent.log" 2>&1 &
AGENT_PID=$!
PIDS+=("$AGENT_PID")
export E2E_AGENT_PID=$AGENT_PID E2E_AGENT_BIN="$TMP/droidmux-agent" E2E_AGENT_LOG="$TMP/agent.log" E2E_TUN_PORT=$TUN_PORT E2E_ECHO_PORT=$ECHO_PORT TMP

python3 - "$C2_PORT" "$TUN_PUBLIC" <<'PY'
import concurrent.futures
import json
import re
import socket
import sys
import time
import urllib.error
import urllib.request

c2_port = int(sys.argv[1])
tun_public = int(sys.argv[2])
base = f"http://127.0.0.1:{c2_port}"


def http_json(path, obj=None):
    headers = {"Authorization": "Bearer e2e-operator"}
    if obj is not None:
        headers["Content-Type"] = "application/json"
        req = urllib.request.Request(base + path, data=json.dumps(obj).encode(), headers=headers)
    else:
        req = urllib.request.Request(base + path, headers=headers)
    with urllib.request.urlopen(req, timeout=3) as resp:
        return json.load(resp)


def http_status(path, headers=None, method="GET", obj=None):
    data = None
    if obj is not None:
        data = json.dumps(obj).encode()
    req = urllib.request.Request(base + path, data=data, headers=headers or {}, method=method)
    try:
        with urllib.request.urlopen(req, timeout=3) as resp:
            resp.read()
            return resp.status
    except urllib.error.HTTPError as e:
        return e.code


assert http_status("/api/devices") == 401, "expected 401 without operator token"
assert http_status("/api/devices", {"Authorization": "Bearer e2e-viewer"}) == 200, "viewer GET should be allowed"
assert http_status("/") == 200, "WebUI index should stay public"

viewer_status = http_status(
    "/api/tasks/broadcast",
    {"Authorization": "Bearer e2e-viewer", "Content-Type": "application/json"},
    method="POST",
    obj={"task_type": "shell", "params": {"cmd": "id"}, "timeout": 5},
)
assert viewer_status == 403, f"viewer POST broadcast status={viewer_status}"


def wait_device():
    for _ in range(50):
        try:
            devices = http_json("/api/devices")["devices"]
            dev = next((d for d in devices if d["device_id"] == "e2e-device"), None)
            if dev and dev["online"]:
                return dev
        except Exception:
            pass
        time.sleep(0.2)
    raise AssertionError("device e2e-device did not register")


dev = wait_device()
caps = set(dev.get("capabilities", []))
assert {"shell", "echo", "ping"} <= caps, f"capabilities: {caps}"


def run_task(task_type, params, want_status):
    tid = http_json(
        "/api/devices/e2e-device/tasks",
        {"task_type": task_type, "params": params, "timeout": 5},
    )["task_id"]
    for _ in range(60):
        task = http_json("/api/tasks/" + tid)
        if task["status"] in ("completed", "failed", "timed_out"):
            assert task["status"] == want_status, f"{task_type}: {task}"
            return task
        time.sleep(0.1)
    raise AssertionError("task timed out: " + tid)


task = run_task("shell", {"cmd": "printf e2e-ok"}, "completed")
data = task["result"]["data"]
assert data["exit_code"] == 0 and data["stdout"] == "e2e-ok", data

task = run_task("ping", {}, "completed")
assert task["result"]["data"]["pong"] is True, task

task = run_task("shell", {"cmd": "echo oops >&2; exit 4"}, "failed")
data = task["result"]["data"]
assert data["exit_code"] == 4 and "oops" in data["stderr"], data

bcast = http_json(
    "/api/tasks/broadcast",
    {"device_ids": ["e2e-device", "missing"], "task_type": "shell", "params": {"cmd": "printf bcast"}, "timeout": 5},
)
assert len(bcast["tasks"]) == 1 and bcast["tasks"][0]["device_id"] == "e2e-device", bcast
assert len(bcast["skipped"]) == 1 and bcast["skipped"][0]["reason"] == "unknown device", bcast
bcast_tid = bcast["tasks"][0]["task_id"]
for _ in range(60):
    bt = http_json("/api/tasks/" + bcast_tid)
    if bt["status"] in ("completed", "failed"):
        break
    time.sleep(0.1)
assert bt["status"] == "completed" and bt["result"]["data"]["stdout"] == "bcast", bt

history = http_json("/api/tasks?device_id=e2e-device&limit=50")
assert any(t["task_id"] == bcast_tid for t in history["tasks"]), "task history missing broadcast task"


def tunnel_round_trip(payload, timeout=5):
    conn = socket.create_connection(("127.0.0.1", tun_public), timeout=timeout)
    conn.settimeout(timeout)
    conn.sendall(payload)
    buf = b""
    while len(buf) < len(payload):
        chunk = conn.recv(65536)
        if not chunk:
            break
        buf += chunk
    conn.close()
    return buf


ready = False
last_err = None
for _ in range(50):
    try:
        if tunnel_round_trip(b"ping-tunnel") == b"ping-tunnel":
            ready = True
            break
    except OSError as e:
        last_err = e
    time.sleep(0.2)
assert ready, f"tunnel not forwarding: {last_err}"

payloads = [(f"stream-{i}-".encode()) * 2048 for i in range(4)]
with concurrent.futures.ThreadPoolExecutor(max_workers=4) as ex:
    results = list(ex.map(lambda p: tunnel_round_trip(p, timeout=10) == p, payloads))
assert all(results), f"tunnel concurrent streams failed: {results}"

with urllib.request.urlopen(base + "/", timeout=3) as resp:
    html = resp.read().decode()
assert 'id="app"' in html, "index missing #app"
match = re.search(r'/assets/[^"]+\.js', html)
assert match, "no JS asset referenced"
with urllib.request.urlopen(base + match.group(0), timeout=3) as resp:
    assert resp.status == 200 and len(resp.read()) > 0

# --- in-flight task recovery: kill the agent mid-task, restart, task requeued and completes ---
import os
import signal
import subprocess

agent_pid = int(os.environ["E2E_AGENT_PID"])
# Long-enough task that we can kill the agent while it is executing.
tid = http_json(
    "/api/devices/e2e-device/tasks",
    {"task_type": "shell", "params": {"cmd": "sleep 3; printf recovered"}, "timeout": 10},
)["task_id"]
for _ in range(50):
    t = http_json("/api/tasks/" + tid)
    if t["status"] == "dispatched":
        break
    time.sleep(0.1)
assert t["status"] == "dispatched", f"task not dispatched before agent kill: {t}"

os.kill(agent_pid, signal.SIGTERM)
for _ in range(50):
    d = next(x for x in http_json("/api/devices")["devices"] if x["device_id"] == "e2e-device")
    if not d["online"]:
        break
    time.sleep(0.1)
assert not d["online"], "device still online after agent kill"

t = http_json("/api/tasks/" + tid)
assert t["status"] == "pending", f"in-flight task not requeued after disconnect: {t}"

restarted = subprocess.Popen(
    [
        os.environ["E2E_AGENT_BIN"],
        "-url", f"ws://127.0.0.1:{c2_port}/ws/device",
        "-device-id", "e2e-device",
        "-model", "e2e-model",
        "-android-version", "14",
        "-heartbeat", "1s",
        "-psk", "e2e-psk",
        "-device-token", "e2e-device-token",
        "-tunnel-url", f"ws://127.0.0.1:{os.environ['E2E_TUN_PORT']}/ws/tunnel",
        "-tunnel-id", "e2e-tunnel",
        "-tunnel-token", "e2e-secret",
        "-tunnel-target", f"127.0.0.1:{os.environ['E2E_ECHO_PORT']}",
    ],
    stdout=open(os.environ["E2E_AGENT_LOG"], "ab"),
    stderr=subprocess.STDOUT,
)
try:
    for _ in range(80):
        t = http_json("/api/tasks/" + tid)
        if t["status"] in ("completed", "failed", "timed_out"):
            break
        time.sleep(0.1)
    assert t["status"] == "completed", f"requeued task did not complete: {t}"
    assert t["result"]["data"]["stdout"] == "recovered", t
finally:
    restarted.terminate()
    restarted.wait(timeout=5)

# --- Phase 1: file_put/file_get roundtrip, streaming shell, cancel, supervisor ---
import base64

# Restart the agent under the supervisor so all Phase 1 checks run against it.
sup = subprocess.Popen(
    [
        os.environ["E2E_AGENT_BIN"],
        "-supervise",
        "-url", f"ws://127.0.0.1:{c2_port}/ws/device",
        "-device-id", "e2e-device",
        "-model", "e2e-model",
        "-android-version", "14",
        "-heartbeat", "1s",
        "-psk", "e2e-psk",
        "-device-token", "e2e-device-token",
        "-tunnel-url", f"ws://127.0.0.1:{os.environ['E2E_TUN_PORT']}/ws/tunnel",
        "-tunnel-id", "e2e-tunnel",
        "-tunnel-token", "e2e-secret",
        "-tunnel-target", f"127.0.0.1:{os.environ['E2E_ECHO_PORT']}",
        "-lock-file", os.path.join(os.environ["TMP"], "sup.lock"),
    ],
    stdout=open(os.environ["E2E_AGENT_LOG"], "ab"),
    stderr=subprocess.STDOUT,
)
for _ in range(80):
    try:
        d = next(x for x in http_json("/api/devices")["devices"] if x["device_id"] == "e2e-device")
        if d["online"]:
            break
    except Exception:
        pass
    time.sleep(0.1)
assert d["online"], "supervised agent did not register"
ready = False
for _ in range(50):
    try:
        if tunnel_round_trip(b"after-restart") == b"after-restart":
            ready = True
            break
    except OSError:
        pass
    time.sleep(0.2)
assert ready, "in-process tunnel did not recover after supervisor restart"

file_path = os.path.join(os.environ["TMP"], "file-roundtrip.bin")
blob = b"droidmux file channel payload " * 10
put_tid = http_json(
    "/api/devices/e2e-device/tasks",
    {"task_type": "file_put", "params": {"path": file_path, "data_b64": base64.b64encode(blob).decode(), "create_dir": True}, "timeout": 5},
)["task_id"]
for _ in range(60):
    t = http_json("/api/tasks/" + put_tid)
    if t["status"] in ("completed", "failed"):
        break
    time.sleep(0.1)
assert t["status"] == "completed", f"file_put failed: {t}"
assert t["result"]["data"]["size"] == len(blob), t

get_tid = http_json(
    "/api/devices/e2e-device/tasks",
    {"task_type": "file_get", "params": {"path": file_path, "max_bytes": 1024}, "timeout": 5},
)["task_id"]
for _ in range(60):
    t = http_json("/api/tasks/" + get_tid)
    if t["status"] in ("completed", "failed"):
        break
    time.sleep(0.1)
assert t["status"] == "completed", f"file_get failed: {t}"
assert base64.b64decode(t["result"]["data"]["data_b64"]) == blob, t
assert t["result"]["data"]["eof"] is True, t

stream_tid = http_json(
    "/api/devices/e2e-device/tasks",
    {"task_type": "shell", "params": {"cmd": "printf one; sleep 0.3; printf two", "stream": True}, "timeout": 5},
)["task_id"]
seen_partial = False
for _ in range(60):
    t = http_json("/api/tasks/" + stream_tid)
    if t.get("output"):
        seen_partial = True
    if t["status"] in ("completed", "failed"):
        break
    time.sleep(0.05)
assert t["status"] == "completed", f"stream task failed: {t}"
assert seen_partial or t.get("output") == "onetwo", f"no partial output seen: {t}"
assert t["result"]["data"]["stdout"] == "onetwo", t

cancel_tid = http_json(
    "/api/devices/e2e-device/tasks",
    {"task_type": "shell", "params": {"cmd": "sleep 5"}, "timeout": 10},
)["task_id"]
for _ in range(50):
    if http_json("/api/tasks/" + cancel_tid)["status"] == "dispatched":
        break
    time.sleep(0.05)
req = urllib.request.Request(base + "/api/tasks/" + cancel_tid + "/cancel", data=b"{}", headers={"Authorization": "Bearer e2e-operator", "Content-Type": "application/json"}, method="POST")
with urllib.request.urlopen(req, timeout=3) as resp:
    assert resp.status == 200
ct = http_json("/api/tasks/" + cancel_tid)
assert ct["status"] == "cancelled", f"cancel status: {ct}"

# Supervisor: kill the supervised child, expect the supervisor to restart it and re-register.
try:
    child = subprocess.check_output(["pgrep", "-P", str(sup.pid)], text=True).strip().split()
    assert child, "supervisor has no child"
    for pid in child:
        os.kill(int(pid), signal.SIGKILL)
    time.sleep(0.5)
    for _ in range(80):
        d = next(x for x in http_json("/api/devices")["devices"] if x["device_id"] == "e2e-device")
        if d["online"]:
            break
        time.sleep(0.1)
    assert d["online"], "supervisor did not restart the agent"
finally:
    sup.terminate()
    sup.wait(timeout=5)

print("E2E PASSED: register/heartbeat/shell/ping/error/tunnel(4 streams)/webui/disconnect-requeue/file/stream/cancel/supervise")
PY
