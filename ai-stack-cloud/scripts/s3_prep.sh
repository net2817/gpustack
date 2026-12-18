#!/bin/bash
kubectl get secret -n prime-minio minio -o jsonpath="{.data.root-user}" | base64 -d > /tmp/s3u.txt
kubectl get secret -n prime-minio minio -o jsonpath="{.data.${MINIO_ROOT_PASSWORD:-}}" | base64 -d > /tmp/s3p.txt
python3 - <<'PYIN'
import json
ak = open("/tmp/s3u.txt").read().strip()
sk = open("/tmp/s3p.txt").read().strip()
json.dump({"ak": ak, "sk": sk}, open("/tmp/s3-creds.json", "w"))
print("creds written (masked):", ak, sk[:4] + "...")
PYIN
kubectl cp /tmp/s3-creds.json pime/vllm-qwen05b-otel:/tmp/s3-creds.json 2>/dev/null
kubectl cp /tmp/s3_prep.py pime/vllm-qwen05b-otel:/tmp/s3_prep.py 2>/dev/null
kubectl exec -n pime vllm-qwen05b-otel -- python3 /tmp/s3_prep.py
