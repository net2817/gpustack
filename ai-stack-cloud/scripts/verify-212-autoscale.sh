#!/bin/bash
# 212 验证：Deployment 自动扩缩策略端点（C06 接线）
K="X-API-Key: pime-212-admin"
B=https://172.25.1.212:8090
CA=/data/pime/pki/ca.crt
echo "== 页面含 autoscale 表单"
curl -sk --cacert $CA -o /tmp/pg.html -w "page=%{http_code}\n" $B/
echo "setAutoscale=$(grep -c setAutoscale /tmp/pg.html) loadAutoscale=$(grep -c loadAutoscale /tmp/pg.html)"

echo "== 不存在部署的 autoscale（GET 默认值）"
curl -sk --cacert $CA -H "$K" $B/api/deployments/qwen-05b-prod/autoscale; echo
echo "== 创建临时部署 qwen-as-demo（212 无该模型 → pending）"
curl -sk --cacert $CA -H "$K" -H "Content-Type: application/json" -X POST $B/api/deployments \
  -d '{"name":"qwen-as-demo","model":"qwen2.5-0.5b-instruct","version":"hf-v1","engine":"vllm","replicas":1,"gpus_per_replica":1}' | head -c 160; echo
echo "== 保存自动扩缩策略（min1 max4 p99 800ms）"
curl -sk --cacert $CA -H "$K" -H "Content-Type: application/json" -X POST $B/api/deployments/qwen-as-demo/autoscale \
  -d '{"enabled":true,"min_replicas":1,"max_replicas":4,"p99_ms":800,"scale_down_after_s":300,"cooldown_s":60}' | head -c 400; echo
echo "== 读取策略（cooldown 应被强制 600，scale_down 默认 600→300 允许）"
curl -sk --cacert $CA -H "$K" $B/api/deployments/qwen-as-demo/autoscale; echo
echo "== 删除策略 → 读回默认（enabled=false）"
curl -sk --cacert $CA -H "$K" -X DELETE $B/api/deployments/qwen-as-demo/autoscale; echo
curl -sk --cacert $CA -H "$K" $B/api/deployments/qwen-as-demo/autoscale | head -c 200; echo
echo "== 删除临时部署"
curl -sk --cacert $CA -H "$K" -X DELETE $B/api/deployments/qwen-as-demo; echo
curl -sk --cacert $CA -H "$K" $B/api/deployments; echo
echo "== 网关仍可用"
curl -sk --cacert $CA $B:8091/v1/chat/completions -H "Authorization: Bearer sk-212-biz-01" -H "Content-Type: application/json" \
  -d '{"model":"qwen2.5-0.5b-instruct","messages":[{"role":"user","content":"1+1=?"}],"max_tokens":8}' | head -c 140; echo
