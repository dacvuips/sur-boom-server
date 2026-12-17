#!/usr/bin/env bash
# Sao lưu Postgres của stack bom (cron 03:17 do setup_vps.sh cài). Giữ 14 bản. Chép ra máy khác định kỳ!
set -euo pipefail
dir="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$dir/backups"
chmod 700 "$dir/backups"
pg="$(docker ps -q -f label=com.docker.swarm.service.name=bom_postgres | head -n 1)"
[ -n "$pg" ] || { echo "Không thấy container bom_postgres" >&2; exit 1; }
out="$dir/backups/bom-$(date -u +%Y%m%d-%H%M).sql.gz"
docker exec "$pg" pg_dump -U bom bom | gzip -9 > "$out.tmp"
mv "$out.tmp" "$out"
chmod 600 "$out"
ls -1t "$dir"/backups/bom-*.sql.gz | tail -n +15 | xargs -r rm -f
echo "Đã sao lưu: $out"
