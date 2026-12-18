#!/bin/bash
# gpu01 上诊断 Deployment Pod 状态
echo "== GPU"
nvidia-smi --query-gpu=memory.used,memory.total --format=csv,noheader
echo "== pod events"
kubectl describe pod pime-dep-qwen05b-dep-0 -n pime 2>/dev/null | sed -n '/Events:/,$p' | head -12
echo "== logs size"
kubectl logs pime-dep-qwen05b-dep-0 -n pime 2>&1 | wc -c
echo "== logs tail"
kubectl logs pime-dep-qwen05b-dep-0 -n pime 2>&1 | tail -5
echo "== deployments"
curl -s -H "X-API-Key: ${GPU01_ADMIN_KEY:-}" http://127.0.0.1:18090/api/deployments | python3 -c "import sys,json; d=json.load(sys.stdin)[0]; print(d['status'], repr(d.get('message')), [(r['status'],r['endpoint'],r['restarts'],r.get('last_error','')) for r in d['replicas']])"
echo "== hostport"
curl -s -m 3 -o /dev/null -w "hostport=%{http_code}\n" http://127.0.0.1:40048/v1/models
echo "== pod exec"
kubectl exec pime-dep-qwen05b-dep-0 -n pime -- sh -c "curl -s -m 2 -o /dev/null -w pod8000=%{http_code} http://127.0.0.1:8000/v1/models" 2>&1 | head -2
echo
