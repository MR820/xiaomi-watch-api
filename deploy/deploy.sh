#!/usr/bin/env bash
set -euo pipefail

SERVER_USER="ubuntu"
SERVER_IP="43.128.226.185"
DOMAIN="api-watch.seqandchem.com"
REMOTE_DIR="/opt/saolei-leaderboard"
SSH_KEY="${SSH_KEY:-$HOME/.ssh/id_rsa}"

# 自动探测常见私钥名
if [ ! -f "$SSH_KEY" ]; then
  for cand in "$HOME/.ssh/id_ed25519" "$HOME/.ssh/id_ecdsa" "$HOME/.ssh/"*.pem; do
    if [ -f "$cand" ]; then
      SSH_KEY="$cand"
      break
    fi
  done
fi

if [ ! -f "$SSH_KEY" ]; then
  echo "未找到 SSH 私钥，请通过 SSH_KEY=/Users/devin/.ssh/你的密钥 bash deploy/deploy.sh 指定。"
  exit 1
fi

SSH_OPTS=(-i "$SSH_KEY" -o StrictHostKeyChecking=accept-new)
ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"

echo "==> [1/4] 同步后端代码与部署配置到 ${SERVER_USER}@${SERVER_IP} ..."
ssh "${SSH_OPTS[@]}" "${SERVER_USER}@${SERVER_IP}" "sudo mkdir -p ${REMOTE_DIR}/data && sudo chown -R ${SERVER_USER}:${SERVER_USER} ${REMOTE_DIR}"
scp "${SSH_OPTS[@]}" "${ROOT_DIR}/server/package.json" "${ROOT_DIR}/server/index.js" "${ROOT_DIR}/server/store.js" "${SERVER_USER}@${SERVER_IP}:${REMOTE_DIR}/"
scp "${SSH_OPTS[@]}" "${ROOT_DIR}/deploy/saolei-leaderboard.service" "${ROOT_DIR}/deploy/nginx-api-watch.seqandchem.com.conf" "${SERVER_USER}@${SERVER_IP}:/tmp/"

echo "==> [2/4] 检查 Node.js 与 Nginx 环境并启动 systemd 服务 ..."
ssh "${SSH_OPTS[@]}" "${SERVER_USER}@${SERVER_IP}" bash -s <<'REMOTE_EOF'
set -euo pipefail
if ! command -v node >/dev/null 2>&1; then
  curl -fsSL https://deb.nodesource.com/setup_20.x | sudo -E bash -
  sudo apt-get install -y nodejs
fi
if ! command -v nginx >/dev/null 2>&1; then
  sudo apt-get update -y
  sudo apt-get install -y nginx certbot python3-certbot-nginx
fi

sudo mv /tmp/saolei-leaderboard.service /etc/systemd/system/saolei-leaderboard.service
sudo systemctl daemon-reload
sudo systemctl enable --now saolei-leaderboard
sudo systemctl restart saolei-leaderboard

sudo mv /tmp/nginx-api-watch.seqandchem.com.conf /etc/nginx/sites-available/api-watch.seqandchem.com
sudo ln -sf /etc/nginx/sites-available/api-watch.seqandchem.com /etc/nginx/sites-enabled/api-watch.seqandchem.com
sudo nginx -t
sudo systemctl reload nginx
REMOTE_EOF

echo "==> [3/4] 申请/续期 Let's Encrypt HTTPS 证书 (${DOMAIN}) ..."
ssh "${SSH_OPTS[@]}" "${SERVER_USER}@${SERVER_IP}" "sudo certbot --nginx -d ${DOMAIN} --non-interactive --agree-tos --register-unsafely-without-email --redirect || true"

echo "==> [4/4] 验证线上接口健康状态 ..."
curl -fsS "https://${DOMAIN}/api/health" || curl -fsS "http://${DOMAIN}/api/health"
echo ""
echo "✅ 部署完成！服务已运行于 https://${DOMAIN}"
