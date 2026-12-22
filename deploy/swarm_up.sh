#!/usr/bin/env bash
# TRIỂN KHAI STACK SWARM "bom" (chạy trên VPS manager; GitHub Actions và deploy.sh tự gọi):
#   bash deploy/swarm_up.sh <HUB> [account=<TAG>] [web=<TAG>]
# Không ghi tag image nào -> giữ bản đang chạy (chưa chạy bao giờ -> latest). 2 image build ở 2 repo:
#   repo bom-godot-server -> account=<TAG>,  repo game bom-godot -> web=<TAG>.
# Image private: `docker login` trên manager 1 lần (--with-registry-auth chuyển quyền cho các node).
set -euo pipefail
dir="$(cd "$(dirname "$0")/.." && pwd)"
HUB="${1:?thiếu HUB (tài khoản Docker Hub)}"
shift
STACK=bom
cd "$dir"

# Actions của 2 repo có thể deploy cùng lúc: chạy lần lượt (không thì lần sau đọc tag cũ của image kia).
exec 9>"$dir/.deploy.lock"
flock -w 900 9 || { echo "Đang có lần deploy khác chạy quá 15 phút" >&2; exit 1; }

running_tag() {
	docker service inspect "${STACK}_$1" --format '{{.Spec.TaskTemplate.ContainerSpec.Image}}' 2>/dev/null \
		| sed -E 's/@sha256:.*//; s/.*://' || true
}
ACCOUNT_TAG="$(running_tag account)"; ACCOUNT_TAG="${ACCOUNT_TAG:-latest}"
WEB_TAG="$(running_tag web)"; WEB_TAG="${WEB_TAG:-latest}"
ROOMS_TAG="$(running_tag rooms)"; ROOMS_TAG="${ROOMS_TAG:-latest}"
MATCHD_TAG="$(running_tag matchd)"; MATCHD_TAG="${MATCHD_TAG:-latest}"
for a in "$@"; do
	case "$a" in
		account=*) ACCOUNT_TAG="${a#account=}" ;;
		web=*) WEB_TAG="${a#web=}" ;;
		rooms=*) ROOMS_TAG="${a#rooms=}" ;;
		matchd=*) MATCHD_TAG="${a#matchd=}" ;;
		*) echo "Tham số không hợp lệ: $a (account=<TAG> | web=<TAG>)" >&2; exit 1 ;;
	esac
done
for t in "$ACCOUNT_TAG" "$WEB_TAG" "$ROOMS_TAG" "$MATCHD_TAG" "$HUB"; do
	[[ "$t" =~ ^[A-Za-z0-9_.-]{1,128}$ ]] || { echo "Giá trị không hợp lệ: $t" >&2; exit 1; }
done

[ "$(docker info -f '{{.Swarm.LocalNodeState}}')" = active ] || { echo "Máy này chưa ở trong Swarm (docker swarm init)" >&2; exit 1; }
[ "$(docker info -f '{{.Swarm.ControlAvailable}}')" = true ] || { echo "Phải chạy trên node manager" >&2; exit 1; }
bash deploy/check_env.sh "$dir/stack.env"

if [ -z "$(docker node ls -q --filter node.label=bom.main=true)" ]; then
	echo "Gắn nhãn bom.main=true cho node này (Postgres, account, Caddy chạy ở đây)"
	docker node update --label-add bom.main=true "$(docker info -f '{{.Swarm.NodeID}}')" >/dev/null
fi
mkdir -p client/files download

# Cổng vào: public = Caddy mở 80/443, tự lấy chứng chỉ; proxy = đã có reverse proxy giữ 80/443 (Caddy chỉ nghe :80
# trong mạng Swarm). Ép tay: EDGE=public|proxy trong stack.env.
EDGE="$(grep -E '^EDGE=' stack.env | cut -d= -f2- || true)"
if [ -z "$EDGE" ]; then
	EDGE=public
	for port in 80 443; do
		other="$(docker service ls --format '{{.Name}} {{.Ports}}' | grep -E "(:|\*:)$port->" | grep -v "^${STACK}_caddy " || true)"
		if [ -n "$other" ] || { ss -ltnH "sport = :$port" 2>/dev/null | grep -q . && ! docker service ps "${STACK}_caddy" >/dev/null 2>&1; }; then
			EDGE=proxy
		fi
	done
fi
case "$EDGE" in public|proxy) ;; *) echo "EDGE không hợp lệ: $EDGE (public | proxy)" >&2; exit 1 ;; esac
DOMAIN="$(grep -E '^DOMAIN=' stack.env | cut -d= -f2-)"
stack_files=(-c deploy/stack.yml)
if [ "$EDGE" = public ]; then
	stack_files+=(-c deploy/stack.public.yml); export SITE_ADDR="$DOMAIN"
else
	export SITE_ADDR=":80"
	PROXY_NETWORK="$(grep -E '^PROXY_NETWORK=' stack.env | cut -d= -f2- || true)"
	if [ -n "$PROXY_NETWORK" ]; then
		docker network inspect "$PROXY_NETWORK" >/dev/null 2>&1 || { echo "Không có mạng $PROXY_NETWORK (PROXY_NETWORK trong stack.env)" >&2; exit 1; }
		export PROXY_NETWORK
		stack_files+=(-c deploy/stack.proxynet.yml)
		echo "== Proxy có sẵn tới Caddy qua mạng $PROXY_NETWORK: http://${STACK}_caddy:80"
	fi
fi
# Dải IP proxy/CDN tin được thêm (Cloudflare...): Caddy đọc IP thật của người chơi qua chúng.
export EXTRA_TRUSTED_PROXIES="$(grep -E '^EXTRA_TRUSTED_PROXIES=' stack.env | cut -d= -f2- || true)"
echo "== Cổng vào: $EDGE ($DOMAIN)"

h() { sha256sum "$1" | cut -c1-12; }
export BOM_DIR="$dir" HUB ACCOUNT_TAG WEB_TAG ROOMS_TAG MATCHD_TAG
export H_CADDYFILE="$(h deploy/Caddyfile)"
for f in secrets/*; do
	n="$(basename "$f" | tr '[:lower:]' '[:upper:]')"
	export "H_$n=$(h "$f")"
done

echo "== docker stack deploy $STACK (account:$ACCOUNT_TAG, web:$WEB_TAG)"
wait_flag=()
docker stack deploy --help 2>/dev/null | grep -q -- '--detach' && wait_flag=(--detach=false)
docker stack deploy "${stack_files[@]}" --with-registry-auth --prune "${wait_flag[@]}" "$STACK"

# Secret/config cũ không service nào dùng nữa: xoá (cái đang dùng thì Docker từ chối xoá).
for s in $(docker secret ls --format '{{.Name}}' | grep '^bom_' || true); do docker secret rm "$s" >/dev/null 2>&1 || true; done
for c in $(docker config ls --format '{{.Name}}' | grep '^bom_' || true); do docker config rm "$c" >/dev/null 2>&1 || true; done
docker image prune -f >/dev/null 2>&1 || true
docker stack services "$STACK" --format 'table {{.Name}}\t{{.Replicas}}\t{{.Image}}'
