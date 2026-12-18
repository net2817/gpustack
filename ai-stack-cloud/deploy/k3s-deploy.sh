#!/bin/bash
# k3s 底座标准化部署（PRD F-C14）
#
# 规则：
#   1. 支持 k3s 单节点 / HA（server + 2 agent）
#   2. 禁用 ServiceLB（klipper-lb）与 Traefik，改装 MetalLB
#   3. GPU device plugin（NVIDIA k8s-device-plugin DaemonSet）
#   4. Envoy Gateway v1.9.4（AIBrix 依赖，版本锁定）
#   5. 幂等：每步检测已有状态即跳过，可重复执行
#
# 用法：
#   sudo bash k3s-deploy.sh --mode single|ha [--dry-run] [--root <假根目录，测试用>]
#
# 测试：bash test_idempotent.sh（假 root + 桩二进制，验证二次执行全跳过）
set -u

MODE="single"
DRY_RUN=0
ROOT=""   # 假根目录（测试注入）；空 = 真实 /
K3S_VERSION="v1.31.5+k3s1"
ENVOY_GW_VERSION="v1.9.4"

while [ $# -gt 0 ]; do
  case "$1" in
    --mode) MODE="$2"; shift 2 ;;
    --dry-run) DRY_RUN=1; shift ;;
    --root) ROOT="$2"; shift 2 ;;
    *) echo "未知参数: $1"; exit 2 ;;
  esac
done

# 路径助手（真实/假根目录）
p() { echo "${ROOT}$1"; }

BIN_K3S="$(p /usr/local/bin/k3s)"
UNIT_K3S="$(p /etc/systemd/system/k3s.service)"
KUBECONFIG="$(p /etc/rancher/k3s/k3s.yaml)"
MANIFEST_DIR="$(p /var/lib/rancher/k3s/server/manifests)"
METALLB_NS="metallb-system"
ENVOY_NS="envoy-gateway-system"

log()  { printf '%s\n' "$*"; }
step() { log "==> $*"; }
skip() { log "    跳过（已存在）：$*"; }
run()  {
  if [ "$DRY_RUN" = "1" ]; then
    log "    [dry-run] $*"
    return 0
  fi
  "$@"
}

# kubectl 包装：真实 root 用 k3s kubectl；假 root 用 PATH 里的 kubectl 桩
kc() {
  if [ -n "$ROOT" ]; then
    kubectl "$@"
  else
    "$BIN_K3S" kubectl "$@"
  fi
}

# ---------- 步骤 1：k3s 二进制 ----------
install_k3s() {
  step "k3s 二进制（$K3S_VERSION）"
  if [ -x "$BIN_K3S" ] && "$BIN_K3S" --version 2>/dev/null | grep -q "$K3S_VERSION"; then
    skip "$BIN_K3S"
    return
  fi
  if [ -n "$ROOT" ]; then
    run mkdir -p "$(dirname "$BIN_K3S")"
    run touch "$BIN_K3S" && run chmod +x "$BIN_K3S"
    return
  fi
  run curl -sfL https://rancher-mirror.rancher.cn/k3s/k3s-installation/install.sh |
    run sh -s - server --k3s-version "$K3S_VERSION"
}

# ---------- 步骤 2：k3s server 单元（禁 ServiceLB + Traefik）----------
install_server_unit() {
  step "k3s server systemd 单元（禁用 ServiceLB 与 Traefik）"
  if [ -f "$UNIT_K3S" ] && grep -q "disable=servicelb" "$UNIT_K3S" 2>/dev/null &&
     grep -q "disable=traefik" "$UNIT_K3S" 2>/dev/null; then
    skip "$UNIT_K3S"
    return
  fi
  if [ "$MODE" = "ha" ]; then
    EXTRA="--server https://k3s-lb:6443 --token-file $(p /etc/rancher/k3s/token)"
  else
    EXTRA=""
  fi
  cat <<EOF | run tee "$UNIT_K3S" > /dev/null
[Unit]
Description=Lightweight Kubernetes (ai-stack 底座)
Documentation=https://k3s.io
After=network-online.target

[Service]
Type=exec
ExecStart=/usr/local/bin/k3s server \\
  --disable=servicelb \\    # 禁用 ServiceLB（PRD：改装 MetalLB）
  --disable=traefik \\      # 禁用 Traefik（PRD：Gateway 用 Envoy）
  --write-kubeconfig $KUBECONFIG \\
  --write-kubeconfig-mode 644 \\
  $EXTRA
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
EOF
  run mkdir -p "$(p /etc/rancher/k3s)"
  if [ "$DRY_RUN" != "1" ] && [ -z "$ROOT" ]; then
    systemctl daemon-reload && systemctl enable --now k3s
  fi
}

# ---------- 步骤 3：MetalLB ----------
install_metallb() {
  step "MetalLB（替代 ServiceLB）"
  if kc get ns "$METALLB_NS" > /dev/null 2>&1; then
    skip "namespace $METALLB_NS"
  else
    run sh -c "kubectl apply -f https://raw.githubusercontent.com/metallb/metallb/v0.14.9/config/manifests/metallb-native.yaml"
  fi
  # 地址池（幂等：已存在即跳过）
  if kc get ipaddresspool ai-stack-pool -n "$METALLB_NS" > /dev/null 2>&1; then
    skip "ipaddresspool ai-stack-pool"
  else
    run sh -c "kc apply -f - <<'POOL'
apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata:
  name: ai-stack-pool
  namespace: $METALLB_NS
spec:
  addresses:
  - 172.25.1.240-172.25.1.249
---
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata:
  name: ai-stack-l2
  namespace: $METALLB_NS
POOL"
  fi
}

# ---------- 步骤 4：GPU device plugin ----------
install_gpu_plugin() {
  step "NVIDIA GPU device plugin"
  if kc get ds nvidia-device-plugin-daemonset -n kube-system > /dev/null 2>&1; then
    skip "daemonset nvidia-device-plugin-daemonset"
  else
    run sh -c "kc apply -f https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/v0.17.1/deployments/static/nvidia-device-plugin.yml"
  fi
}

# ---------- 步骤 5：Envoy Gateway v1.9.4（版本锁定）----------
install_envoy_gateway() {
  step "Envoy Gateway $ENVOY_GW_VERSION（AIBrix 依赖，版本锁定）"
  if kc get ns "$ENVOY_NS" > /dev/null 2>&1 &&
     kc get deploy envoy-gateway-controller-manager -n "$ENVOY_NS" -o jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null | grep -q "$ENVOY_GW_VERSION"; then
    skip "Envoy Gateway $ENVOY_GW_VERSION"
  else
    run sh -c "kc apply -f https://github.com/envoyproxy/gateway/releases/download/$ENVOY_GW_VERSION/install.yaml"
  fi
}

# ---------- 主流程 ----------
log "ai-stack 底座部署（mode=$MODE dry_run=$DRY_RUN root=${ROOT:-/真实}）"
install_k3s
install_server_unit
install_metallb
install_gpu_plugin
install_envoy_gateway
step "部署完成（重复执行本脚本验证幂等：全部步骤应显示跳过）"
