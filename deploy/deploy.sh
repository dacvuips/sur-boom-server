#!/usr/bin/env bash
# Triển khai từ MÁY DEV (Git Bash / Linux) lên VPS qua SSH. Cấu hình: deploy/deploy.env (chép deploy.env.example).
#   bash deploy/deploy.sh setup            cài 1 lần: Docker Swarm, /opt/bom, tường lửa, lịch sao lưu
#   bash deploy/deploy.sh env              tạo stack.env + secrets/ NGAY TRÊN VPS (khóa sinh trên VPS, không qua máy dev)
#   bash deploy/deploy.sh account          build + push image account từ máy này rồi deploy (khi chưa dùng Actions)
#   bash deploy/deploy.sh redeploy [account=<TAG>] [web=<TAG>]   deploy lại / quay về bản cũ
#   bash deploy/deploy.sh rooms            build + push image rooms (sảnh/phòng realtime), cập nhật JWT_PUBLIC_KEYS rồi deploy
#   bash deploy/deploy.sh matchd           build image matchd (repo game: SAU build_client_update.py), tạo MATCHD_SECRET rồi deploy
#   bash deploy/deploy.sh client           đẩy gói .pck mới + manifest đã ký (repo game: build/client/)
#   bash deploy/deploy.sh apk              đẩy APK launcher (repo game: build/download/)
#   bash deploy/deploy.sh status | logs <service>
set -euo pipefail
repo="$(cd "$(dirname "$0")/.." && pwd)"
[ -f "$repo/deploy/deploy.env" ] || { echo "Thiếu deploy/deploy.env (chép deploy.env.example)" >&2; exit 1; }
# shellcheck disable=SC1091
source "$repo/deploy/deploy.env"
R="${REMOTE_DIR:-/opt/bom}"
GAME="${GAME_REPO:-$repo/../bom-godot}"
SSH_OPTS=(-p "${SSH_PORT:-22}" -o ServerAliveInterval=30)
ssh_() { ssh "${SSH_OPTS[@]}" "$VPS" "$@"; }

push_deploy_dir() {
	tar -czf - -C "$repo" --exclude=deploy/deploy.env deploy | ssh_ "mkdir -p '$R' && tar --no-same-owner -xzf - -C '$R'"
}

## Đẩy thư mục gói: chỉ gửi file .pck máy chủ chưa có (tên file có mã băm nên không bao giờ ghi đè),
## rồi đổi manifest + chữ ký gần như cùng lúc, cuối cùng xoá gói không thuộc bản này hay bản trước.
push_client() {
	local src="$GAME/build/client"
	[ -f "$src/manifest.json" ] && [ -f "$src/manifest.json.sig" ] || { echo "Thiếu $src/manifest.json(.sig) — chạy tools/client/build_client_update.py ở repo game" >&2; exit 1; }
	local have missing=()
	have="$(ssh_ "mkdir -p '$R/client/files' && ls '$R/client/files'")"
	for f in "$src"/files/*.pck; do
		n="$(basename "$f")"
		grep -qxF "$n" <<<"$have" || missing+=("$n")
	done
	if [ ${#missing[@]} -gt 0 ]; then
		echo "== Gửi ${#missing[@]} gói mới: ${missing[*]}"
		tar -cf - -C "$src/files" "${missing[@]}" | ssh_ "cd '$R/client/files' && tar -xf - && chmod 644 ${missing[*]}"
	fi
	scp -P "${SSH_PORT:-22}" -q "$src/manifest.json" "$VPS:$R/client/manifest.json.new"
	scp -P "${SSH_PORT:-22}" -q "$src/manifest.json.sig" "$VPS:$R/client/manifest.json.sig.new"
	ssh_ "bash -s" <<EOF
set -e
cd '$R/client'
[ -f manifest.json ] && cp manifest.json manifest.prev.json && cp manifest.json.sig manifest.prev.json.sig
mv manifest.json.sig.new manifest.json.sig
mv manifest.json.new manifest.json
keep="\$(cat manifest.json manifest.prev.json 2>/dev/null | grep -oE '"file": *"[a-z0-9_-]+\.pck"' | grep -oE '[a-z0-9_-]+\.pck' | sort -u)"
for f in files/*.pck; do grep -qxF "\$(basename "\$f")" <<<"\$keep" || rm -f "\$f"; done
echo "== Bản cài trên máy chủ: \$(grep -oE '"version": *[0-9]+' manifest.json)"
EOF
}

push_apk() {
	local src="$GAME/build/download"
	ls "$src"/*.apk >/dev/null 2>&1 || { echo "Thiếu $src/*.apk — chạy tools/client/build_launcher_apk.py --publish" >&2; exit 1; }
	tar -cf - -C "$src" . | ssh_ "mkdir -p '$R/download' && tar -xf - -C '$R/download' && chmod -R a+rX '$R/download'"
	echo "== APK: https://$DOMAIN/download/$(basename "$(ls "$src"/*.apk | head -n1)")"
}

case "${1:-}" in
	setup)
		push_deploy_dir
		ssh_ "bash '$R/deploy/setup_vps.sh' '$R'"
		;;
	env)
		push_deploy_dir
		ssh_ "bash -s" <<EOF
set -euo pipefail
cd '$R'
umask 077
mkdir -p secrets
rnd() { openssl rand -base64 "\$1" | tr -d '\n'; }
if [ ! -s secrets/password_pepper ]; then
	rnd 32 > secrets/password_pepper
	rnd 32 > secrets/token_hmac_key
	rnd 32 > secrets/jwt_private_key
	openssl rand -hex 18 > secrets/db_password
	printf 'postgres://bom:%s@postgres:5432/bom?sslmode=disable' "\$(cat secrets/db_password)" > secrets/database_url
	echo "Đã tạo khóa mới trong $R/secrets — SAO LƯU thư mục này (mất password_pepper = mất mọi mật khẩu)."
else
	echo "secrets/ đã có — giữ nguyên."
fi
chmod 600 secrets/*
if [ ! -f stack.env ]; then
	cat > stack.env <<ENV
DOMAIN=$DOMAIN
JWT_KID=k\$(openssl rand -hex 4)
JWT_ISSUER=bom-account
ACCESS_TTL=15m
REFRESH_TTL=720h
PACK_TTL=2h
RATE_LIMIT_IP_PER_MIN=60
GM_ACCOUNTS=
# EDGE=public|proxy (bỏ trống = tự nhận)
ENV
	chmod 600 stack.env
	echo "Đã tạo stack.env"
fi
EOF
		;;
	account)
		tag="$(date -u +%Y%m%d-%H%M)-local"
		docker build -t "$HUB/bom-account:$tag" "$repo/account"
		docker push "$HUB/bom-account:$tag"
		push_deploy_dir
		ssh_ "cd '$R' && bash deploy/swarm_up.sh '$HUB' 'account=$tag'"
		;;
	rooms)
		tag="$(date -u +%Y%m%d-%H%M)-local"
		docker build -t "$HUB/bom-rooms:$tag" "$repo/rooms"
		docker tag "$HUB/bom-rooms:$tag" "$HUB/bom-rooms:latest"
		if [ "$HUB" = local ]; then   # không có registry: gửi image thẳng sang VPS
			docker save "$HUB/bom-rooms:$tag" "$HUB/bom-rooms:latest" | gzip | ssh_ 'gunzip | docker load'
		else
			docker push "$HUB/bom-rooms:$tag"
			docker push "$HUB/bom-rooms:latest"
		fi
		push_deploy_dir
		# Khóa CÔNG KHAI cho server phòng: lấy từ seed Ed25519 trên VPS (khóa bí mật không rời VPS).
		ssh_ "bash -s" <<'PUB'
set -euo pipefail
cd /opt/bom
kid="$(grep -E '^JWT_KID=' stack.env | cut -d= -f2-)"
seed_hex="$(base64 -d secrets/jwt_private_key | head -c 32 | od -An -v -tx1 | tr -d ' \n')"
der_hex="302e020100300506032b657004220420${seed_hex}"
pub_b64="$(printf "$(printf '%s' "$der_hex" | sed 's/../\\x&/g')" | openssl pkey -inform DER -pubout -outform DER 2>/dev/null | tail -c 32 | base64 | tr -d '\n')"
line="JWT_PUBLIC_KEYS=${kid}:${pub_b64}"
grep -v '^JWT_PUBLIC_KEYS=' stack.env > stack.env.tmp || true
printf '%s\n' "$line" >> stack.env.tmp
chmod 600 stack.env.tmp && mv stack.env.tmp stack.env
echo "Đã cập nhật JWT_PUBLIC_KEYS (kid $kid)"
PUB
		ssh_ "cd '$R' && bash deploy/swarm_up.sh '$HUB' 'rooms=$tag'"
		;;
	matchd)
		tag="$(date -u +%Y%m%d-%H%M)-local"
		[ -f "$GAME/build/web/index.pck" ] || { echo "Thiếu $GAME/build/web/index.pck — chạy tools/client/build_client_update.py ở repo game" >&2; exit 1; }
		docker build -t "$HUB/bom-matchd:$tag" -f "$GAME/docker/matchd/Dockerfile" "$GAME"
		docker tag "$HUB/bom-matchd:$tag" "$HUB/bom-matchd:latest"
		if [ "$HUB" = local ]; then
			docker save "$HUB/bom-matchd:$tag" "$HUB/bom-matchd:latest" | gzip | ssh_ 'gunzip | docker load'
		else
			docker push "$HUB/bom-matchd:$tag"
			docker push "$HUB/bom-matchd:latest"
		fi
		push_deploy_dir
		# khóa dùng chung rooms <-> matchd: sinh NGAY TRÊN VPS một lần, không qua máy dev
		ssh_ "cd '$R' && { grep -q '^MATCHD_SECRET=' stack.env || { printf 'MATCHD_SECRET=%s\n' \"\$(openssl rand -hex 24)\" >> stack.env; echo 'Đã tạo MATCHD_SECRET'; }; }"
		# rooms đọc MATCHD_SECRET lúc khởi động: deploy lại cả hai
		ssh_ "cd '$R' && bash deploy/swarm_up.sh '$HUB' 'matchd=$tag' && docker service update --force --detach bom_rooms >/dev/null"
		;;
	redeploy)
		shift
		push_deploy_dir
		ssh_ "cd '$R' && bash deploy/swarm_up.sh '$HUB' $*"
		;;
	client) push_client ;;
	apk) push_apk ;;
	status) ssh_ "docker stack services bom; docker stack ps bom --filter desired-state=running --format 'table {{.Name}}\t{{.Node}}\t{{.CurrentState}}\t{{.Error}}'" ;;
	logs) ssh_ "docker service logs --tail 200 -f bom_${2:-account}" ;;
	*) sed -n '2,10p' "$0"; exit 1 ;;
esac
