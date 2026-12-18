#!/bin/bash
# gpu01 本地 PIME server（Deployment 版：--dep-launcher k8s；2026-12-17 升级）
PID=$(cat /data/pime/serve.pid 2>/dev/null)
if [ -n "$PID" ] && ps -p $PID > /dev/null 2>&1; then
  kill $PID; sleep 2
  ps -p $PID > /dev/null 2>&1 && kill -9 $PID
fi
cd /data/pime
nohup ./pime-server --db /data/pime/db/cloud.db --ctrl 0.0.0.0:18090 --gw 0.0.0.0:18091 \
  --admin-keys ${GPU01_ADMIN_KEY:-} --model-pool /data/pime/models --lora-pool /data/pime/lora \
  -launcher none --dep-launcher k8s --k8s-namespace pime --auth-mode local \
  --hf-endpoint https://hf-mirror.com \
  --gw-routes '{"qwen2.5-0.5b-instruct":[{"model":"qwen2.5-0.5b-instruct","weight":100,"url":"http://127.0.0.1:8100"}]}' \
  --gw-keys '[{"key":"${GPU01_BIZ_KEY:-}","name":"ak-gpu01","project":"demo","rpm_limit":120}]' \
  > /data/pime/serve.log 2>&1 &
echo $! > /data/pime/serve.pid
sleep 2
grep -E "Deployment 副本运行时|控制面|统一推理网关" /data/pime/serve.log | tail -3
