#!/bin/bash
# gpu01 真机 Deployment 闭环验证（K8s Pod）：创建 → running → 网关推理 → 缩 0 → 删除
# 用法：bash /tmp/gpu01-dep-e2e.sh
set -u
K="X-API-Key: ${GPU01_ADMIN_KEY:-}"
B=http://127.0.0.1:18090
GW=http://127.0.0.1:18091
NAME=qwen05b-dep

echo "== 1. 创建部署 $NAME（qwen2.5-0.5b-instruct@hf-v1，vllm，1 副本，gpu_mem_util 0.4）"
curl -s -H "$K" -H "Content-Type: application/json" -X POST $B/api/deployments -d '{
  "name":"qwen05b-dep","model":"qwen2.5-0.5b-instruct","version":"hf-v1","engine":"vllm",
  "image":"docker.io/local-pime/vllm-openai:v0.18.0","replicas":1,"gpus_per_replica":1,
  "ctx_len":4096,"gpu_mem_util":0.4}' | head -c 260; echo

echo "== 2. 等待 running（最多 240s）"
for i in $(seq 1 48); do
  OUT=$(curl -s -H "$K" $B/api/deployments | python3 -c "
import sys,json
d=json.load(sys.stdin)
if not d: print('none'); raise SystemExit
d=d[0]
print(d['status'], '|', d.get('message','')[:70], '|', [(r['status'],r['port'],r['endpoint'],r['restarts']) for r in d['replicas']])
")
  echo "[$((i*5))s] $OUT"
  case "$OUT" in running*) break;; esac
  sleep 5
done

echo "== 3. Pod 状态"
kubectl get pods -n pime -o wide 2>&1 | head -6

echo "== 4. 网关推理（model=$NAME）"
curl -s -m 30 $GW/v1/chat/completions -H "Authorization: Bearer ${GPU01_BIZ_KEY:-}" -H "Content-Type: application/json" \
  -d "{\"model\":\"$NAME\",\"messages\":[{\"role\":\"user\",\"content\":\"1+1=?\"}],\"max_tokens\":16}" | head -c 400; echo

echo "== 5. 缩到 0（期望副本=0）"
curl -s -H "$K" -H "Content-Type: application/json" -X POST $B/api/deployments/$NAME/scale -d '{"replicas":0}' | head -c 160; echo
sleep 8
curl -s -H "$K" $B/api/deployments | python3 -c "
import sys,json
d=json.load(sys.stdin)
if d: print('status=', d[0]['status'], 'replicas=', len(d[0]['replicas']))
else: print('empty')
"
echo "-- Pod 应已删除"
kubectl get pods -n pime 2>&1 | head -5
echo "-- 路由应已摘除（期望 404）"
curl -s -m 10 -o /tmp/gw404.txt -w "gw=%{http_code}\n" $GW/v1/chat/completions -H "Authorization: Bearer ${GPU01_BIZ_KEY:-}" -H "Content-Type: application/json" \
  -d "{\"model\":\"$NAME\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":8}"
head -c 200 /tmp/gw404.txt; echo

echo "== 6. 删除部署"
curl -s -H "$K" -X DELETE $B/api/deployments/$NAME; echo
curl -s -H "$K" $B/api/deployments; echo
echo "== 7. 其他服务复验（vllm-qwen05b-otel 8101 仍 200？）"
curl -s -m 5 -o /dev/null -w "otel8101=%{http_code}\n" http://127.0.0.1:8101/v1/models
