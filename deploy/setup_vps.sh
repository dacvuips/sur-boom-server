#!/usr/bin/env bash
# Chạy 1 lần trên VPS (deploy.sh setup tự gọi qua SSH): Docker Swarm, thư mục /opt/bom, tường lửa, lịch sao lưu.
set -euo pipefail
R="${1:-/opt/bom}"
command -v docker >/dev/null || { curl -fsSL https://get.docker.com | sh; }
if [ "$(docker info -f '{{.Swarm.LocalNodeState}}')" != active ]; then
	addr="$(hostname -I | awk '{print $1}')"
	docker swarm init --advertise-addr "$addr"
fi
install -d -m 755 "$R" "$R/deploy" "$R/client" "$R/client/files" "$R/download"
install -d -m 700 "$R/secrets" "$R/backups"
# Tường lửa: chỉ SSH + 80 + 443 (chỉ khi ufw đang bật — không tự bật để khỏi khoá mất SSH).
if command -v ufw >/dev/null && ufw status | grep -q "Status: active"; then
	ufw allow OpenSSH; ufw allow 80/tcp; ufw allow 443/tcp; ufw allow 443/udp
fi
# Cổng quản lý Swarm (2377, 7946, 4789) không được mở ra Internet: chỉ dùng giữa các node trong mạng riêng.
line="17 3 * * * bash $R/deploy/backup_db.sh >> $R/backups/backup.log 2>&1"
# (crontab -l lỗi khi chưa có lịch nào: "|| true" để set -o pipefail không dừng script)
( { crontab -l 2>/dev/null || true; } | grep -v 'deploy/backup_db.sh' || true; echo "$line" ) | crontab -
echo "Xong. Thư mục: $R"
