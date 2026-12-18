#!/bin/bash
# gpu01 最新 Deployment Pod 日志与状态
echo "== date: $(date)"
echo "== pods"
kubectl get pods -n pime -o wide 2>&1 | head -8
echo "== deployment state"
curl -s -H "X-API-Key: ${GPU01_ADMIN_KEY:-}" http://127.0.0.1:18090/api/deployments | python3 -c "import sys,json; d=json.load(sys.stdin)[0]; print(d['status'], d.get('message'), [(r['status'],r['restarts'],r['port']) for r in d['replicas']])"
echo "== latest pod log dir"
for d in $(ls -dt /var/log/pods/pime_pime-dep-qwen05b-dep-0_*/ 2>/dev/null | head -1); do
  echo "dir: $d"
  wc -c "$d/engine/0.log" 2>/dev/null
  cut -c1-300 "$d/engine/0.log" 2>/dev/null | tail -30
done
echo "== gpu mem"
nvidia-smi --query-gpu=memory.used,memory.total --format=csv,noheader
nvidia-smi --query-compute-apps=pid,used_memory --format=csv,noheader 2>/dev/null | head -5
