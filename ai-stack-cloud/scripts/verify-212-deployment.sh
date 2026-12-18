#!/bin/bash
# 212 验证脚本（Deployment 对象 + Prime 风格控制台部署后探活）
K=pime-212-admin
B=https://172.25.1.212:8090
CA=/data/pime/pki/ca.crt
echo "--- / 页面 ---"
code=$(curl -sk --cacert $CA -o /tmp/pg.html -w "%{http_code}" $B/)
echo "http=$code size=$(wc -c < /tmp/pg.html)"
echo "pg-accent=$(grep -c 'pg-accent' /tmp/pg.html) deployment_tab=$(grep -c 'data-v=\"deployments\"' /tmp/pg.html)"
echo "--- 关键端点 ---"
for p in nodes models deployments quota users prices keyquota evals releases audit catalog lora engines; do
  rm -f /tmp/r.json
  c=$(curl -sk --cacert $CA -H "X-API-Key: $K" -o /tmp/r.json -w "%{http_code}" $B/api/$p)
  printf "%-12s %s %s\n" "$p" "$c" "$(head -c 60 /tmp/r.json)"
done
echo "--- Deployment 生命周期 ---"
curl -sk --cacert $CA -H "X-API-Key: $K" -H "Content-Type: application/json" -X POST $B/api/deployments \
  -d '{"name":"qwen-05b-prod","model":"qwen2.5-0.5b-instruct","version":"hf-v1","engine":"vllm","replicas":2,"gpus_per_replica":1,"ctx_len":4096}' -o /tmp/d1.json -w "create=%{http_code}\n"
head -c 200 /tmp/d1.json; echo
sleep 1
curl -sk --cacert $CA -H "X-API-Key: $K" $B/api/deployments | head -c 400; echo
curl -sk --cacert $CA -H "X-API-Key: $K" -X POST $B/api/deployments/qwen-05b-prod/scale -H "Content-Type: application/json" -d '{"replicas":1}' -o /dev/null -w "scale=%{http_code}\n"
curl -sk --cacert $CA -H "X-API-Key: $K" -X DELETE $B/api/deployments/qwen-05b-prod -o /dev/null -w "delete=%{http_code}\n"
curl -sk --cacert $CA -H "X-API-Key: $K" $B/api/deployments; echo
echo "--- 网关静态路由仍可用（真推理） ---"
curl -sk --cacert $CA $B:8091/v1/chat/completions -H "Authorization: Bearer sk-212-biz-01" -H "Content-Type: application/json" \
  -d '{"model":"qwen2.5-0.5b-instruct","messages":[{"role":"user","content":"1+1=?"}],"max_tokens":12}' | head -c 220; echo
