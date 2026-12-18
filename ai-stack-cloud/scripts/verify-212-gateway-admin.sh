#!/bin/bash
# 212 验证：PRIME 品牌 + 网关 Key/Adapter 控制台管理
K="X-API-Key: pime-212-admin"
B=https://172.25.1.212:8090
GW=https://172.25.1.212:8091
CA=/data/pime/pki/ca.crt
echo "== 页面（PRIME 品牌 + 网关 tab）"
curl -sk --cacert $CA -o /tmp/pg.html -w "page=%{http_code}\n" $B/
echo "PRIME字样=$(grep -o 'PRIME' /tmp/pg.html | wc -l)  PIME残留=$(grep -o '>PIME<' /tmp/pg.html | wc -l)  网关tab=$(grep -c 'data-v=\"gateway\"' /tmp/pg.html)"
grep -o '<title>[^<]*</title>' /tmp/pg.html | head -1

echo "== 网关 Key 列表（应含 -gw-keys 种子 sk-212-biz-01，脱敏）"
curl -sk --cacert $CA -H "$K" $B/api/gwkeys; echo
echo "== 网关 Adapter 列表"
curl -sk --cacert $CA -H "$K" $B/api/gwadapters; echo

echo "== 新增 Key sk-212-biz-02 → 网关用它推理"
curl -sk --cacert $CA -H "$K" -H "Content-Type: application/json" -X POST $B/api/gwkeys \
  -d '{"key":"sk-212-biz-02","name":"演示业务2","project":"demo2","rpm_limit":30}' | head -c 200; echo
curl -sk --cacert $CA $GW/v1/chat/completions -H "Authorization: Bearer sk-212-biz-02" -H "Content-Type: application/json" \
  -d '{"model":"qwen2.5-0.5b-instruct","messages":[{"role":"user","content":"1+1=?"}],"max_tokens":10}' | head -c 160; echo
echo "== 列表（2 个 Key）"
curl -sk --cacert $CA -H "$K" $B/api/gwkeys; echo

echo "== 用 key_id 删除新 Key → 应 401"
KID=$(curl -sk --cacert $CA -H "$K" $B/api/gwkeys | python3 -c "import sys,json; print([k['key_id'] for k in json.load(sys.stdin) if k['name']=='演示业务2'][0])")
echo "key_id=$KID"
curl -sk --cacert $CA -H "$K" -X DELETE $B/api/gwkeys/$KID; echo
curl -sk --cacert $CA -o /dev/null -w "after_delete=%{http_code}\n" $GW/v1/chat/completions -H "Authorization: Bearer sk-212-biz-02" -H "Content-Type: application/json" -d '{"model":"qwen2.5-0.5b-instruct","messages":[{"role":"user","content":"hi"}],"max_tokens":5}'

echo "== Adapter 注册（基路由不存在应报错；已存在路由 qwen2.5-0.5b-instruct 可注册）"
curl -sk --cacert $CA -H "$K" -H "Content-Type: application/json" -X POST $B/api/gwadapters -d '{"adapter":"lora-nope","base":"no-such-route"}' | head -c 160; echo
curl -sk --cacert $CA -H "$K" -H "Content-Type: application/json" -X POST $B/api/gwadapters -d '{"adapter":"lora-demo","base":"qwen2.5-0.5b-instruct"}' | head -c 160; echo
curl -sk --cacert $CA -H "$K" $B/api/gwadapters; echo
curl -sk --cacert $CA -H "$K" -X DELETE $B/api/gwadapters/lora-demo; echo
curl -sk --cacert $CA -H "$K" $B/api/gwadapters; echo

echo "== 旧 Key 仍可用（sk-212-biz-01）"
curl -sk --cacert $CA $GW/v1/chat/completions -H "Authorization: Bearer sk-212-biz-01" -H "Content-Type: application/json" \
  -d '{"model":"qwen2.5-0.5b-instruct","messages":[{"role":"user","content":"1+1=?"}],"max_tokens":8}' | head -c 120; echo
