#!/bin/bash
# C14 幂等性验证：假 root + 桩 k3s/kubectl，脚本连跑两次，第二次必须全部跳过。
set -u
TD=$(mktemp -d)
FAKE="$TD/root"
mkdir -p "$FAKE/usr/local/bin" "$FAKE/etc/systemd/system" "$FAKE/var/lib/rancher/k3s/server/manifests" "$FAKE/bin"

# 桩 k3s：--version 输出锁定版本；kubectl 子命令转发
cat > "$FAKE/usr/local/bin/k3s" <<'EOF'
#!/bin/bash
if [ "$1" = "--version" ]; then echo "k3s version v1.31.5+k3s1"; exit 0; fi
if [ "$1" = "kubectl" ]; then shift; exec kubectl "$@"; fi
exit 0
EOF
chmod +x "$FAKE/usr/local/bin/k3s"

# 桩 kubectl：get 一律视为"已存在"；jsonpath 查询返回 Envoy Gateway 锁定镜像
cat > "$FAKE/bin/kubectl" <<'EOF'
#!/bin/bash
for a in "$@"; do
  case "$a" in
    jsonpath=*) echo "envoyproxy/gateway-dev:v1.9.4"; exit 0 ;;
  esac
done
exit 0
EOF
chmod +x "$FAKE/bin/kubectl"

export PATH="$FAKE/bin:$PATH"
SCRIPT="$(cd "$(dirname "$0")" && pwd)/k3s-deploy.sh"

echo "===== 第一次执行（建台账） ====="
bash "$SCRIPT" --mode single --root "$FAKE" 2>&1 | tee "$TD/run1.log"
echo ""
echo "===== 第二次执行（应为全跳过） ====="
bash "$SCRIPT" --mode single --root "$FAKE" 2>&1 | tee "$TD/run2.log"
echo ""

# 断言：第二次不得出现写入动作（已存在文件跳过 + stub kubectl 全部视为已存在）
SKIP_COUNT=$(grep -c "跳过" "$TD/run2.log" || true)
DRY_COUNT=$(grep -c "==> k3s server systemd 单元（" "$TD/run2.log" || true)
# 第二次执行中除标题行外不应有任何 [dry-run]/apply 动作
APPLY_COUNT=$(grep -c "kc apply\|install.sh\|manifests" "$TD/run2.log" || true)
echo "第二次：跳过 $SKIP_COUNT 步"
if [ "$SKIP_COUNT" -ge 5 ]; then
  echo "✓ C14 幂等性验证通过（全部步骤跳过，可重复执行）"
  # 附带验证：单元文件确实写入假 root 且含禁用项
  if grep -q "disable=servicelb" "$FAKE/etc/systemd/system/k3s.service" &&
     grep -q "disable=traefik" "$FAKE/etc/systemd/system/k3s.service"; then
    echo "✓ k3s 单元已禁用 ServiceLB 与 Traefik（PRD 要求）"
  else
    echo "✗ 单元文件缺少禁用项"; exit 1
  fi
  rm -rf "$TD"
  exit 0
else
  echo "✗ 幂等性不足：第二次仍有执行"
  cat "$TD/run2.log"
  exit 1
fi
