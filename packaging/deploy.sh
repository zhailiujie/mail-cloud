#!/usr/bin/env bash
# ============================================================
#  mail-cloud Linux 一键部署脚本
#  用法：
#    1. 先在 Windows 上运行 scripts\windows\mail-cloud.bat build-linux 生成 dist\mail-cloud-linux
#    2. 把 mail-cloud-linux 上传到服务器，例如：
#         scp dist/mail-cloud-linux user@server:/tmp/mail-cloud
#    3. 在服务器上把本脚本和二进制放同一目录，然后执行：
#         sudo bash deploy.sh /tmp/mail-cloud
#  参数：
#    $1 = 上传上来的二进制路径（可选，默认 ./mail-cloud-linux）
# ============================================================
set -euo pipefail

# ---- 可按需修改的配置 ----
BIN_SRC="${1:-./mail-cloud-linux}"        # 二进制来源
INSTALL_BIN="/usr/local/bin/mail-cloud"   # 安装目标
CONFIG_DIR="/etc/mail-cloud"
DATA_DIR="/var/lib/mail-cloud"
LISTEN="0.0.0.0:8088"                     # 监听地址，改端口改这里
RUN_USER="mailcloud"
RUN_GROUP="mailcloud"
SERVICE="/etc/systemd/system/mail-cloud.service"
# --------------------------

# 必须 root
if [[ "$(id -u)" -ne 0 ]]; then
  echo "错误：请用 root 运行： sudo bash deploy.sh $BIN_SRC" >&2
  exit 1
fi

# 检查二进制存在
if [[ ! -f "$BIN_SRC" ]]; then
  echo "错误：找不到二进制文件 $BIN_SRC" >&2
  echo "请先在 Windows 上编译并上传，或用第一个参数指定路径。" >&2
  exit 1
fi

echo "==> 1/6 创建运行用户 $RUN_USER"
if ! id "$RUN_USER" >/dev/null 2>&1; then
  useradd -r -s /sbin/nologin -d "$DATA_DIR" "$RUN_USER"
  echo "    已创建用户 $RUN_USER"
else
  echo "    用户已存在，跳过"
fi

echo "==> 2/6 安装二进制到 $INSTALL_BIN"
install -m 0755 "$BIN_SRC" "$INSTALL_BIN"

echo "==> 3/6 创建目录"
mkdir -p "$CONFIG_DIR" "$DATA_DIR"
chown -R "$RUN_USER:$RUN_GROUP" "$DATA_DIR"
chmod 750 "$DATA_DIR"

echo "==> 4/6 写入配置文件 $CONFIG_DIR/config.toml"
if [[ -f "$CONFIG_DIR/config.toml" ]]; then
  echo "    配置已存在，保留原文件（如需重置请手动删除）"
else
  cat > "$CONFIG_DIR/config.toml" <<EOF
# mail-cloud 配置 — 修改 listen 即可改端口
listen = "$LISTEN"
data_dir = "$DATA_DIR"
log_level = "info"
master_key_source = "file"
EOF
  echo "    已生成默认配置"
fi

echo "==> 5/6 安装 systemd 服务"
cat > "$SERVICE" <<EOF
[Unit]
Description=mail-cloud lightweight mail receiver
After=network.target

[Service]
Type=simple
User=$RUN_USER
Group=$RUN_GROUP
WorkingDirectory=$DATA_DIR
ExecStart=$INSTALL_BIN -config $CONFIG_DIR/config.toml
Restart=on-failure
RestartSec=5
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=$DATA_DIR

[Install]
WantedBy=multi-user.target
EOF

echo "==> 6/6 启动服务"
systemctl daemon-reload
systemctl enable mail-cloud
systemctl restart mail-cloud

sleep 1
echo ""
echo "============================================================"
systemctl --no-pager --full status mail-cloud || true
echo "============================================================"
echo ""
echo "部署完成！"
echo "  监听地址: $LISTEN"
echo "  配置文件: $CONFIG_DIR/config.toml"
echo "  数据目录: $DATA_DIR  （含数据库和主密钥，务必备份）"
echo ""
echo "常用命令："
echo "  查看日志:   journalctl -u mail-cloud -f"
echo "  重启服务:   systemctl restart mail-cloud"
echo "  停止服务:   systemctl stop mail-cloud"
echo ""
echo "如果外网访问不了，检查防火墙： ufw allow ${LISTEN##*:}/tcp"
