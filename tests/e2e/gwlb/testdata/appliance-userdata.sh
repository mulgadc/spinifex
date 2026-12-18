#!/bin/bash
# GWLB appliance for the e2e suite: a GENEVE reflector on UDP 6081 and a TCP
# health listener on port 80. Each new inner flow writes one console line with
# the three GWLB options, so the runner reads the appliance's view of the path.
set -eu
mkdir -p /tmp/health && echo ok > /tmp/health/index.html
nohup python3 -m http.server 80 --bind 0.0.0.0 --directory /tmp/health > /dev/null 2>&1 &

cat > /tmp/reflector.py <<'PYEOF'
import socket, struct

GWLB_CLASS = 0x0108
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(("0.0.0.0", 6081))
seen = set()
console = open("/dev/console", "w")

def options(data):
    end = 8 + (data[0] & 0x3F) * 4
    out, i = {}, 8
    while i + 4 <= end:
        cls, typ, ln = struct.unpack("!HBB", data[i:i + 4])
        size = (ln & 0x1F) * 4
        if cls == GWLB_CLASS:
            out[typ] = data[i + 4:i + 4 + size]
        i += 4 + size
    return out, end

while True:
    data, addr = s.recvfrom(65535)
    if len(data) < 8:
        continue
    opts, end = options(data)
    inner = data[end:]
    if len(inner) >= 20 and inner[0] >> 4 == 4:
        src = socket.inet_ntoa(inner[12:16])
        dst = socket.inet_ntoa(inner[16:20])
        key = (src, dst, inner[9])
        if key not in seen:
            seen.add(key)
            vpce = opts.get(1, b"")
            attach = opts.get(2, b"")
            cookie = opts.get(3, b"")
            console.write("GWLBOPT vpce=%s attach=%s cookie=%s proto=%d %s>%s\n" % (
                vpce.hex(), attach.hex(), cookie.hex(), inner[9], src, dst))
            console.flush()
    s.sendto(data, (addr[0], 6081))
PYEOF
nohup python3 /tmp/reflector.py > /tmp/reflector.log 2>&1 &
echo "GWLBAPPLIANCE ready" > /dev/console
