#!/bin/bash
# 212 验证脚本（Prime 风格控制台部署后探活）
K=pime-212-admin
B=https://172.25.1.212:8090
CA=/data/pime/pki/ca.crt
echo "--- / 页面 ---"
code=$(curl -sk --cacert $CA -o /tmp/pg.html -w "%{http_code}" $B/)
echo "http=$code size=$(wc -c < /tmp/pg.html)"
echo "pg-accent=$(grep -c 'pg-accent' /tmp/pg.html) outfit=$(grep -c 'Outfit' /tmp/pg.html)"
grep -o 'PIME 算力平台控制台 · PRIME 璞睿' /tmp/pg.html | head -1
echo "--- API 探活 ---"
for p in nodes models quota users prices keyquota evals releases audit catalog lora engines; do
  rm -f /tmp/r.json
  c=$(curl -sk --cacert $CA -H "X-API-Key: $K" -o /tmp/r.json -w "%{http_code}" $B/api/$p)
  printf "%-10s %s %s\n" "$p" "$c" "$(head -c 90 /tmp/r.json)"
done
echo "--- healthz / metrics ---"
curl -sk --cacert $CA -o /dev/null -w "healthz=%{http_code}\n" $B/healthz
curl -sk --cacert $CA -o /dev/null -w "metrics=%{http_code}\n" $B/metrics
