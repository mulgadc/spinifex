#!/bin/bash
# Probe client for the OVN NLB e2e cases. A small JSON server on TCP:9090 runs
# one network action per POST and answers with JSON. It runs no shell commands
# except "ip neigh show <address>" and the legacy probe "nc -w2 <address> <port>".

cat > /tmp/ovnclient.py << 'PYEOF'
import http.server, ipaddress, json, socket, socketserver, subprocess, threading, urllib.error, urllib.request

SESSIONS = {}
LOCK = threading.Lock()

def status_of(exc):
    if isinstance(exc, ConnectionRefusedError):
        return "refused"
    if isinstance(exc, (socket.timeout, TimeoutError)):
        return "timeout"
    if isinstance(exc, ConnectionResetError):
        return "reset"
    return "error"

def addr(req):
    return str(ipaddress.ip_address(req["ip"]))

def read_line(s):
    buf = b""
    try:
        while b"\n" not in buf:
            d = s.recv(4096)
            if not d:
                return buf, ("ok" if buf else "closed")
            buf += d
    except OSError as e:
        if not buf:
            return buf, status_of(e)
    return buf, "ok"

def op_tcp(req):
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.settimeout(float(req.get("timeout", 5)))
    try:
        s.connect((addr(req), int(req["port"])))
    except OSError as e:
        s.close()
        return {"status": status_of(e), "error": str(e)}
    out = {"status": "connected", "local_ip": s.getsockname()[0], "peer_ip": s.getpeername()[0]}
    if req.get("send"):
        s.sendall(req["send"].encode() + b"\n")
        data, state = read_line(s)
        out["reply"] = data.decode(errors="replace").strip()
        out["read"] = state
    s.close()
    return out

def op_udp(req):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.settimeout(float(req.get("timeout", 5)))
    try:
        s.sendto(req.get("send", "ping").encode(), (addr(req), int(req["port"])))
        data, frm = s.recvfrom(4096)
    except OSError as e:
        s.close()
        return {"status": status_of(e), "error": str(e)}
    s.close()
    return {"status": "reply", "reply": data.decode(errors="replace").strip(), "from_ip": frm[0]}

def op_open(req):
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.settimeout(float(req.get("timeout", 5)))
    try:
        # A fixed source port lets two clients send identical five-tuples.
        if req.get("sport"):
            s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            s.bind(("0.0.0.0", int(req["sport"])))
        s.connect((addr(req), int(req["port"])))
    except OSError as e:
        s.close()
        return {"status": status_of(e), "error": str(e)}
    with LOCK:
        SESSIONS[req["id"]] = s
    return {"status": "connected", "local_ip": s.getsockname()[0], "local_port": s.getsockname()[1],
            "peer_ip": s.getpeername()[0]}

def op_xchg(req):
    with LOCK:
        s = SESSIONS.get(req["id"])
    if s is None:
        return {"status": "error", "error": "no such session"}
    s.settimeout(float(req.get("timeout", 5)))
    peer = s.getpeername()[0]
    try:
        s.sendall(req["send"].encode() + b"\n")
    except OSError as e:
        return {"status": status_of(e), "error": str(e), "peer_ip": peer}
    data, state = read_line(s)
    return {"status": state, "reply": data.decode(errors="replace").strip(), "peer_ip": peer}

def op_close(req):
    with LOCK:
        s = SESSIONS.pop(req["id"], None)
    if s is not None:
        s.close()
    return {"status": "closed"}

# One HTTP GET; the answer is the status code, also for an error status.
def op_http(req):
    url = "http://%s:%d%s" % (addr(req), int(req["port"]), req.get("path", "/"))
    try:
        with urllib.request.urlopen(url, timeout=float(req.get("timeout", 5))) as r:
            code = r.status
    except urllib.error.HTTPError as e:
        code = e.code
    except OSError as e:
        return {"status": status_of(e), "error": str(e)}
    return {"status": "ok", "rc": code}

def op_neigh(req):
    r = subprocess.run(["ip", "neigh", "show", addr(req)], capture_output=True, text=True, timeout=5)
    return {"status": "ok", "entry": r.stdout.strip()}

# The legacy NLB probe: nc sends an empty line, then EOF, and prints the answer.
def op_nc(req):
    try:
        r = subprocess.run(["nc", "-w2", addr(req), str(int(req["port"]))], input="\n",
                           capture_output=True, text=True, timeout=10)
    except subprocess.TimeoutExpired:
        return {"status": "timeout"}
    return {"status": "connected" if r.stdout.strip() else "empty", "reply": r.stdout.strip(),
            "rc": r.returncode, "error": r.stderr.strip()[:200]}

OPS = {"nc": op_nc, "tcp": op_tcp, "udp": op_udp, "open": op_open, "xchg": op_xchg, "close": op_close, "neigh": op_neigh,
       "http": op_http}

class Handler(http.server.BaseHTTPRequestHandler):
    def reply(self, code, body):
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)
    def do_GET(self):
        self.reply(200, {"status": "ok"})
    def do_POST(self):
        try:
            n = int(self.headers.get("Content-Length", 0))
            req = json.loads(self.rfile.read(n).decode())
            out = OPS[req["op"]](req)
        except Exception as exc:
            self.reply(400, {"status": "bad", "error": str(exc)})
            return
        self.reply(200, out)
    def log_message(self, *a, **kw):
        pass

class Server(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True

Server(("0.0.0.0", 9090), Handler).serve_forever()
PYEOF
nohup python3 /tmp/ovnclient.py > /tmp/ovnclient.log 2>&1 &
