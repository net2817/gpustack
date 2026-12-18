import boto3, json, hashlib

creds = json.load(open("/tmp/s3-creds.json"))
s3 = boto3.client("s3", endpoint_url="http://10.96.1.252:9000",
                  aws_access_key_id=creds["ak"], aws_secret_access_key=creds["sk"],
                  region_name="us-east-1")
with open("/workspace/lora/med-lora/v1/adapter_model.safetensors", "rb") as f:
    s3.put_object(Bucket="pime-eval", Key="lora/med-lora/v1/adapter_model.safetensors", Body=f)
with open("/workspace/lora/med-lora/v1/adapter_config.json", "rb") as f:
    s3.put_object(Bucket="pime-eval", Key="lora/med-lora/v1/adapter_config.json", Body=f)
r = s3.get_object(Bucket="pime-eval", Key="lora/med-lora/v1/adapter_model.safetensors")
local = open("/workspace/lora/med-lora/v1/adapter_model.safetensors", "rb").read()
h1 = hashlib.sha256(local).hexdigest()
h2 = hashlib.sha256(r["Body"].read()).hexdigest()
print("upload+download sha match:", h1 == h2)
print("s3://pime-eval/lora/med-lora/v1/ ready for s3:// consumption test")
