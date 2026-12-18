#!/bin/bash
# 诊断 gpu01 上 gpu01 主机名解析（Go/curl 探测会走哪些地址）
python3 - <<'PY'
import socket
try:
    infos = socket.getaddrinfo("gpu01", 40842, type=socket.SOCK_STREAM)
    for fam, typ, proto, canon, sa in infos[:12]:
        print(fam, sa)
except Exception as e:
    print("getaddrinfo error:", e)
PY
echo "--- /etc/hosts"
cat /etc/hosts
echo "--- getent hosts gpu01"
getent hosts gpu01 | head -5
echo "--- getent ahostsv4 gpu01"
getent ahostsv4 gpu01 | head -3
