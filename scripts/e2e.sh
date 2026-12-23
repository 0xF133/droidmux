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
C2_PID=$!
PIDS+=("$C2_PID")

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


class MiniWS:
    def __init__(self, path, timeout=5):
        import base64 as _b64, os as _os
        self.sock = socket.create_connection(("127.0.0.1", c2_port), timeout=timeout)
        key = _b64.b64encode(_os.urandom(16)).decode()
        req = (
            f"GET {path} HTTP/1.1\r\nHost: 127.0.0.1:{c2_port}\r\n"
            "Upgrade: websocket\r\nConnection: Upgrade\r\n"
            f"Sec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n\r\n"
        )
        self.sock.sendall(req.encode())
        buf = b""
        while b"\r\n\r\n" not in buf:
            chunk = self.sock.recv(4096)
            if not chunk:
                raise RuntimeError("ws handshake closed")
            buf += chunk
        head, self.buf = buf.split(b"\r\n\r\n", 1)
        if b" 101 " not in head.split(b"\r\n")[0]:
            raise RuntimeError(f"ws handshake failed: {head.split(chr(13).encode())[0]!r}")

    def _read_exact(self, n):
        while len(self.buf) < n:
            chunk = self.sock.recv(65536)
            if not chunk:
                raise EOFError("ws closed")
            self.buf += chunk
        out, self.buf = self.buf[:n], self.buf[n:]
        return out

    def send(self, data, opcode=2):
        import os as _os, struct as _struct
        mask = _os.urandom(4)
        n = len(data)
        header = bytes([0x80 | opcode])
        if n < 126:
            header += bytes([0x80 | n])
        elif n < 65536:
            header += bytes([0x80 | 126]) + _struct.pack(">H", n)
        else:
            header += bytes([0x80 | 127]) + _struct.pack(">Q", n)
        masked = bytes(b ^ mask[i % 4] for i, b in enumerate(data))
        self.sock.sendall(header + mask + masked)

    def recv_frame(self):
        import struct as _struct
        b = self._read_exact(2)
        opcode = b[0] & 0x0F
        masked = b[1] & 0x80
        ln = b[1] & 0x7F
        if ln == 126:
            ln = _struct.unpack(">H", self._read_exact(2))[0]
        elif ln == 127:
            ln = _struct.unpack(">Q", self._read_exact(8))[0]
        mask = self._read_exact(4) if masked else None
        data = self._read_exact(ln)
        if mask:
            data = bytes(x ^ mask[i % 4] for i, x in enumerate(data))
        return opcode, data

    def recv_binary(self):
        while True:
            op, data = self.recv_frame()
            if op == 9:
                self.send(data, opcode=10)
                continue
            if op == 8:
                return None
            if op == 2:
                return data

    def close(self):
        try:
            self.sock.close()
        except Exception:
            pass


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

# --- File manager REST API: list, chunked upload, download, delete, audit ---
import urllib.parse

api_file = os.path.join(os.environ["TMP"], "file-api.bin")
op_headers = {"Authorization": "Bearer e2e-operator"}
listing = http_json("/api/devices/e2e-device/files?path=" + urllib.parse.quote(os.environ["TMP"]))
assert any(e["name"] == "file-roundtrip.bin" for e in listing["entries"]), listing
assert any(e["name"] == "file-roundtrip.bin" and e["kind"] == "file" for e in listing["entries"]), listing


def raw_put(query, data):
    req = urllib.request.Request(
        base + "/api/devices/e2e-device/files/content?" + query,
        data=data,
        headers=op_headers,
        method="PUT",
    )
    with urllib.request.urlopen(req, timeout=10) as resp:
        return json.load(resp)


part1 = b"A" * (400 * 1024)
part2 = b"B" * (300 * 1024)
up1 = raw_put("path=" + urllib.parse.quote(api_file) + "&append=0&mode=644&create_dir=1", part1)
assert up1["size"] == len(part1), up1
up2 = raw_put("path=" + urllib.parse.quote(api_file) + "&append=1", part2)
assert up2["size"] == len(part1) + len(part2), up2

got = b""
offset = 0
for _ in range(10):
    req = urllib.request.Request(
        base + "/api/devices/e2e-device/files/content?path=" + urllib.parse.quote(api_file)
        + f"&offset={offset}&limit={512 * 1024}",
        headers=op_headers,
    )
    with urllib.request.urlopen(req, timeout=10) as resp:
        chunk = resp.read()
        eof = resp.headers.get("X-DroidMux-EOF") == "true"
    got += chunk
    offset += len(chunk)
    if eof:
        break
assert got == part1 + part2, (len(got), len(part1) + len(part2))

# Viewer can read but not write.
viewer_list = urllib.request.Request(
    base + "/api/devices/e2e-device/files?path=" + urllib.parse.quote(os.environ["TMP"]),
    headers={"Authorization": "Bearer e2e-viewer"},
)
with urllib.request.urlopen(viewer_list, timeout=5) as resp:
    assert resp.status == 200
viewer_put = urllib.request.Request(
    base + "/api/devices/e2e-device/files/content?path=" + urllib.parse.quote(api_file),
    data=b"x",
    headers={"Authorization": "Bearer e2e-viewer"},
    method="PUT",
)
try:
    urllib.request.urlopen(viewer_put, timeout=3)
    raise AssertionError("viewer upload should be forbidden")
except urllib.error.HTTPError as e:
    assert e.code == 403, e.code

req = urllib.request.Request(
    base + "/api/devices/e2e-device/files?path=" + urllib.parse.quote(api_file),
    headers=op_headers,
    method="DELETE",
)
with urllib.request.urlopen(req, timeout=5) as resp:
    assert json.load(resp)["deleted"] is True
assert not os.path.exists(api_file)
audit_files = http_json("/api/audit?action=file_upload&limit=10")
assert audit_files["entries"], audit_files

# --- Interactive terminal: open session, run a command, exit, audit ---
term_ws = MiniWS("/ws/operator/terminal?device_id=e2e-device&token=e2e-operator&cols=120&rows=40")
term_ws.sock.settimeout(5)
term_ws.send(b"printf TERM-E2E\\n\n")
term_out = b""
deadline = time.time() + 5
while b"TERM-E2E" not in term_out and time.time() < deadline:
    try:
        chunk = term_ws.recv_binary()
    except (socket.timeout, EOFError, ConnectionResetError, OSError):
        break
    if chunk is None:
        break
    term_out += chunk
assert b"TERM-E2E" in term_out, f"terminal output: {term_out!r}"
term_ws.send(b"exit 3\n")
deadline = time.time() + 5
term_closed = False
while time.time() < deadline:
    try:
        chunk = term_ws.recv_binary()
    except (EOFError, ConnectionResetError, OSError):
        term_closed = True
        break
    except socket.timeout:
        break
    if chunk is None:
        term_closed = True
        break
term_ws.close()
assert term_closed, "terminal did not close after exit"
for _ in range(30):
    if http_json("/api/audit?action=terminal_open&limit=5")["entries"]:
        break
    time.sleep(0.1)
assert http_json("/api/audit?action=terminal_open&limit=5")["entries"], "terminal_open audit missing"
for _ in range(30):
    close_entries = http_json("/api/audit?action=terminal_close&limit=5")["entries"]
    if close_entries:
        break
    time.sleep(0.1)
assert close_entries and "exit=3" in close_entries[0]["detail"], close_entries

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

print("E2E PASSED: register/heartbeat/shell/ping/error/tunnel(4 streams)/webui/disconnect-requeue/file/stream/cancel/supervise/files/terminal")
PY

# --- Persistence across server restart: task/audit history survives and paginates ---
kill "$C2_PID" 2>/dev/null || true
wait "$C2_PID" 2>/dev/null || true

"$TMP/droidmux-server" -addr "127.0.0.1:$C2_PORT" -psk e2e-psk -operator-token e2e-operator \
  -viewer-token e2e-viewer -device-tokens-file "$TMP/device-tokens.json" \
  -state-file "$TMP/state.json" >"$TMP/c2-restart.log" 2>&1 &
PIDS+=("$!")

python3 - "$C2_PORT" <<'PY'
import json
import sys
import time
import urllib.request

base = f"http://127.0.0.1:{int(sys.argv[1])}"
headers = {"Authorization": "Bearer e2e-operator"}


def get(path):
    req = urllib.request.Request(base + path, headers=headers)
    with urllib.request.urlopen(req, timeout=3) as resp:
        return json.load(resp)


for _ in range(50):
    try:
        get("/api/devices")
        break
    except Exception:
        time.sleep(0.1)
else:
    raise AssertionError("restarted server did not become ready")

page1 = get("/api/tasks?limit=2")
# Active (restored pending) tasks may be prepended to the first history page.
assert len(page1["tasks"]) >= 2, page1
assert page1["has_more"] is True and page1["next_cursor"], page1
page2 = get("/api/tasks?limit=2&cursor=" + page1["next_cursor"])
assert len(page2["tasks"]) == 2, page2
ids1 = {t["task_id"] for t in page1["tasks"]}
ids2 = {t["task_id"] for t in page2["tasks"]}
assert not (ids1 & ids2), f"cursor pagination returned duplicate tasks: {page1['next_cursor']} p1={[(t['task_id'][:8], t['status'], t.get('seq')) for t in page1['tasks']]} p2={[(t['task_id'][:8], t['status'], t.get('seq')) for t in page2['tasks']]}"

completed = get("/api/tasks?status=completed&limit=100")
assert completed["tasks"] and all(t["status"] == "completed" for t in completed["tasks"]), completed
assert all("seq" in t for t in completed["tasks"]), "history tasks missing seq"

by_id = get("/api/tasks/" + page1["tasks"][0]["task_id"])
assert by_id["task_id"] == page1["tasks"][0]["task_id"], by_id

audit1 = get("/api/audit?limit=2")
assert len(audit1["entries"]) == 2, audit1
assert audit1["has_more"] is True and audit1["next_cursor"], audit1
assert all(e.get("hash") for e in audit1["entries"]), "audit hash missing"
audit2 = get("/api/audit?limit=2&cursor=" + audit1["next_cursor"])
assert not ({e["seq"] for e in audit1["entries"]} & {e["seq"] for e in audit2["entries"]})
filtered = get("/api/audit?action=task_create&limit=10")
assert filtered["entries"] and all(e["action"] == "task_create" for e in filtered["entries"]), filtered
print("E2E PASSED: persistence across restart (task/audit history, cursor pagination, filters)")
PY
