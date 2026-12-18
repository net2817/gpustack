#!/bin/bash
# gpu01：停本地测试 agent（127.0.0.1:18090），查看状态
pkill -f "ai-stack agent --endpoint http://127.0.0.1:18090" 2>/dev/null
sleep 1
echo "== agents"
ps aux | grep "ai-stack agent" | grep -v grep | awk '{print $2, $12, $13, $14}' | head -4
echo "== pods"
kubectl get pods -n pime 2>&1 | head -4
echo "== gpu"
nvidia-smi --query-gpu=memory.used,memory.total --format=csv,noheader
echo "== local deployments"
curl -s -H "X-API-Key: ${GPU01_ADMIN_KEY:-}" http://127.0.0.1:18090/api/deployments
echo
