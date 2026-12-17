#!/usr/bin/env bash
# Kiểm tra stack.env + secrets/ trên VPS trước khi deploy: thiếu khóa / còn giá trị mẫu / quyền file quá rộng -> dừng.
set -euo pipefail
envf="${1:?thiếu đường dẫn stack.env}"
dir="$(dirname "$envf")"
fail=0
[ -f "$envf" ] || { echo "Thiếu $envf (chạy: deploy.sh env)" >&2; exit 1; }
for k in DOMAIN JWT_KID; do
	grep -qE "^$k=.+" "$envf" || { echo "stack.env thiếu $k" >&2; fail=1; }
done
if grep -qE '^(JWT_PRIVATE_KEY|PASSWORD_PEPPER|TOKEN_HMAC_KEY|DB_PASSWORD|DATABASE_URL)=' "$envf"; then
	echo "stack.env không được chứa khóa bí mật (để trong secrets/)" >&2; fail=1
fi
for s in db_password database_url jwt_private_key password_pepper token_hmac_key; do
	f="$dir/secrets/$s"
	if [ ! -s "$f" ]; then echo "Thiếu secrets/$s" >&2; fail=1; continue; fi
	grep -q '^DOI_' "$f" && { echo "secrets/$s còn giá trị mẫu" >&2; fail=1; }
	perm="$(stat -c '%a' "$f")"
	[ "$perm" = 600 ] || [ "$perm" = 400 ] || { echo "secrets/$s quyền $perm — phải 600" >&2; fail=1; }
done
grep -qE '^GM_ACCOUNTS=.+' "$envf" && echo "Lưu ý: GM_ACCOUNTS đang bật: $(grep -E '^GM_ACCOUNTS=' "$envf" | cut -d= -f2-)"
exit $fail
