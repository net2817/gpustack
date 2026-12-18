#!/bin/bash
# gpu01：升级 agent（上报 address）+ 本地 pime-server（address 端点优先）
set -u
cd /data/pime

# 1) agent 二进制替换 + 重启两个 agent 进程
\cp -f ./ai-stack ./ai-stack.bak-20261217
if [ -f ./ai-stack.new ]; then mv -f ./ai-stack.new ./ai-stack; fi
chmod +x ./ai-stack
# 指向 212 的常驻 agent（agent.sh 管理）
OLD=$(cat agent.pid 2>/dev/null)
[ -n "$OLD" ] && kill "$OLD" 2>/dev/null
pkill -f "ai-stack agent --endpoint http://127.0.0.1:18090" 2>/dev/null
sleep 1
bash ./agent.sh
# 本地 agent（指向本机 18090，用于本地 Deployment 测试）
(nohup ./ai-stack agent --endpoint http://127.0.0.1:18090 --node-id gpu01 --interval 15 > /data/pime/agent-local.log 2>&1 &)
sleep 3
echo "== agent 进程"
ps aux | grep "ai-stack agent" | grep -v grep | awk '{print $2, $12, $13, $14}'

# 2) 本地 pime-server 二进制替换 + 重启（gpu01-serve-dep.sh：--dep-launcher k8s）
\cp -f ./pime-server ./pime-server.bak-20261217-dep2
if [ -f ./pime-server.new ]; then mv -f ./pime-server.new ./pime-server; fi
chmod +x ./pime-server
bash ./gpu01-serve-dep.sh 2>&1 | tail -3
sleep 1
echo "== nodes（应带 address=172.25.1.52）"
curl -s -H "X-API-Key: ${GPU01_ADMIN_KEY:-}" http://127.0.0.1:18090/api/nodes | head -c 300; echo
echo "== deployments"
curl -s -H "X-API-Key: ${GPU01_ADMIN_KEY:-}" http://127.0.0.1:18090/api/deployments; echo
