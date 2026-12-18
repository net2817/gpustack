import boto3, botocore
ep = "http://10.96.1.252:9000"
s3 = boto3.client("s3", endpoint_url=ep, aws_access_key_id="admin",
                  aws_secret_access_key="Z0EgeTxPt9" + __import__("os").environ.get("S3_PW_SUFFIX", ""),
                  region_name="us-east-1")
buckets = [b["Name"] for b in s3.list_buckets()["Buckets"]]
print("buckets:", buckets[:8])
if "pime-eval" not in buckets:
    s3.create_bucket(Bucket="pime-eval")
    print("created pime-eval")
# 上传一个测试权重文件（从 /tmp/lora-adapter 生成已在 Pod？没有——直接写一个小文件）
import json
body = json.dumps({"probe": "s3-connectivity", "ts": "2026-12-17"}).encode()
s3.put_object(Bucket="pime-eval", Key="probe/hello.json", Body=body)
r = s3.get_object(Bucket="pime-eval", Key="probe/hello.json")
print("roundtrip ok:", r["Body"].read() == body)
