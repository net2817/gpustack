#!/bin/bash
# gpu01 探活地址可达性检查
echo "gpu01: $(curl -s -m 3 -o /dev/null -w '%{http_code}' http://gpu01:40048/v1/models)"
echo "127.0.0.1: $(curl -s -m 3 -o /dev/null -w '%{http_code}' http://127.0.0.1:40048/v1/models)"
echo "172.25.1.52: $(curl -s -m 3 -o /dev/null -w '%{http_code}' http://172.25.1.52:40048/v1/models)"
echo "--- ahostsv4 gpu01"
getent ahostsv4 gpu01 | head -3
echo "--- /etc/hosts"
grep -E "gpu01|172.25.1.52" /etc/hosts | head -3
