# Triển khai lên VPS (Docker Swarm)

Kiến trúc, cách chia gói và phần chống hack: `../bom-godot/docs/DEPLOY.md`.

```
stack "bom" (deploy/stack.yml)
  caddy    80/443 (TLS Let's Encrypt), cổng duy nhất mở ra Internet      mạng edge + backend
  account  Go, 1 bản sao, cập nhật start-first (không gián đoạn khi đổi bản) mạng backend (internal, mã hóa)
  web      nginx không root, 2 bản sao: trang giới thiệu + bản Web /play/   mạng edge
  postgres 16, dữ liệu ở volume, không mở cổng                               mạng backend
Khóa: Docker secrets bom_*_<mã băm>, sinh trên VPS và không bao giờ đi qua máy dev hay GitHub.
Gói .pck / manifest: /opt/bom/client (bind mount, chỉ đọc), APK: /opt/bom/download.
```

## Cài lần đầu

Cần: một VPS Ubuntu/Debian (từ 2 GB RAM, 20 GB đĩa trống; riêng gói đã khoảng 1,5 GB vì giữ 2 bản), một tên miền
có bản ghi A trỏ về VPS, và SSH bằng khóa.

1. Trên máy dev, chép `deploy/deploy.env.example` thành `deploy/deploy.env` rồi điền `HUB`, `VPS`, `DOMAIN`.
2. Chạy `bash deploy/deploy.sh setup`: cài Docker, bật Swarm, tạo `/opt/bom`, mở tường lửa (nếu ufw đang bật),
   đặt lịch sao lưu 3h17 mỗi ngày.
3. Chạy `bash deploy/deploy.sh env`: sinh khóa **ngay trên VPS** vào `/opt/bom/secrets/` và tạo `stack.env`.
   **Sao lưu `/opt/bom/secrets/`** ra nơi an toàn, vì mất `password_pepper` là mất mọi mật khẩu.
4. Trên VPS, đăng nhập Docker Hub một lần: `docker login` (image để private).
5. Đưa account lên: push repo này lên GitHub (Actions tự chạy) hoặc chạy `bash deploy/deploy.sh account`.
6. Đưa game lên: push repo `bom-godot` (Actions build gói, Web, APK) hoặc làm tay từ máy dev:
   - ở repo game: `python tools/client/build_client_update.py --sign-key ~/.bom-keys/manifest_signing.pem --apk-url https://DOMAIN/download/bom.apk`
     và `python tools/client/build_launcher_apk.py --api-url https://DOMAIN --release --publish`;
   - ở repo này: `bash deploy/deploy.sh apk`, sau đó `bash deploy/deploy.sh client`, rồi
     `bash deploy/deploy.sh redeploy web=<TAG>` sau khi đã push image `bom-web`.
7. Kiểm tra: `curl https://DOMAIN/healthz` và `bash deploy/deploy.sh status`.

### VPS dùng chung có Nginx Proxy Manager (đang chạy cho boom.jx1lite.site)

Trong `/opt/bom/stack.env` đặt:
- `EDGE=proxy` và `PROXY_NETWORK=nginx_proxy-net`: Caddy của bom nối vào mạng của NPM, không phải khởi động lại NPM.
- `EXTRA_TRUSTED_PROXIES=<dải IP Cloudflare>`, vì tên miền bật proxy Cloudflare.

Tên miền được thêm vào NPM bằng file cấu hình tùy chỉnh `/data/nginx/custom/http.conf` (volume `proxy-data` của
`nginx_app`), không qua giao diện NPM:
- `server_name boom.jx1lite.site` chuyển tới `http://bom_caddy:80`;
- dùng chứng chỉ có sẵn `npm-7`, vì Cloudflare để SSL "Full" giống `play.jx1lite.site`;
- `proxy_buffering off` để gói .pck lớn không bị ghi tạm ra đĩa.

Sửa file đó xong thì chạy `docker exec <nginx_app> nginx -t && docker exec <nginx_app> nginx -s reload`.
Muốn quản lý trong giao diện NPM: tạo Proxy Host `boom.jx1lite.site` → `http://bom_caddy:80` (Advanced:
`proxy_buffering off; proxy_read_timeout 300s;`), **rồi xoá** `http.conf` và reload, để không bị trùng tên miền.

Image build trên máy dev (`HUB=local` trong `deploy/deploy.env`) rồi gửi bằng
`docker save local/bom-web:TAG | gzip | ssh VPS 'gunzip | docker load'`, sau đó chạy `deploy.sh redeploy web=TAG`.

### VPS đã có reverse proxy khác giữ 80/443

`swarm_up.sh` tự nhận ra (`EDGE=proxy`): khi đó Caddy chỉ nghe `127.0.0.1:8088`. Proxy có sẵn cần chuyển toàn bộ
`https://DOMAIN` về `http://127.0.0.1:8088` và giữ header `X-Forwarded-For`/`X-Forwarded-Proto`. Muốn ép một chế độ
thì đặt `EDGE=public` hoặc `EDGE=proxy` trong `stack.env`.

## GitHub Actions

Repo này (`.github/workflows/deploy.yml`): khi push `account/` hoặc `deploy/`, chạy test, govulncheck, build image
`bom-account`, rồi deploy. Repo game (`.github/workflows/client.yml`): build gói, Web, APK, image `bom-web`, rồi deploy.

| Loại | Tên | Ghi chú |
|---|---|---|
| variable | `DOCKER_HUB_USERNAME`, `DOMAIN`, `VPS_HOST`, `VPS_USER` | |
| variable | `VPS_PORT` (22), `REMOTE_DIR` (/opt/bom), `VPS_PLATFORM` (linux/arm64 nếu VPS ARM) | không bắt buộc |
| secret | `DOCKER_HUB_PASSWORD` | Access Token Docker Hub (Read & Write), không dùng mật khẩu đăng nhập |
| secret | `VPS_SSH_KEY` | khóa SSH **riêng cho CI** (`ssh-keygen -t ed25519`), thêm khóa công khai vào `~/.ssh/authorized_keys` |
| secret | `VPS_KNOWN_HOSTS` | `ssh-keyscan -p PORT HOST` (chống giả mạo máy chủ SSH) |

Ngoài ra, tạo environment `production` và bật "Required reviewers" để duyệt tay mỗi lần lên máy thật.
Các secret riêng của repo game (khóa ký manifest, keystore) xem `../bom-godot/docs/DEPLOY.md`.

## Vận hành

| Việc | Lệnh |
|---|---|
| Trạng thái / log | `bash deploy/deploy.sh status`, `bash deploy/deploy.sh logs account` |
| Quay về bản cũ | `bash deploy/deploy.sh redeploy account=<TAG cũ>` (hoặc `web=<TAG>`) |
| Quay về gói cũ | trên VPS: `cd /opt/bom/client && cp manifest.prev.json.sig manifest.json.sig && cp manifest.prev.json manifest.json` (gói của bản trước vẫn được giữ) |
| Sao lưu CSDL | tự động 3h17 (`/opt/bom/backups`, giữ 14 bản); làm tay: `bash /opt/bom/deploy/backup_db.sh` |
| Khóa tài khoản | `docker exec -it $(docker ps -qf name=bom_postgres) psql -U bom -c "UPDATE accounts SET status='banned' WHERE username='x'"` |
| Xem gian lận | `... psql -U bom -c "SELECT * FROM profile_violations ORDER BY id DESC LIMIT 50"` |
| Đổi khóa JWT | sinh khóa mới vào `secrets/jwt_private_key`, đổi `JWT_KID` trong `stack.env`, rồi `redeploy` (mọi người phải đăng nhập lại) |

Không bao giờ đổi `password_pepper` khi đã có người chơi.

## Bảo mật đã bật

- Chỉ Caddy mở ra Internet. Postgres và account nằm trên mạng `internal` có mã hóa. `/internal/*` trả 404 từ ngoài.
- account chạy distroless, không root, không shell. Khóa đọc qua Docker secrets (`*_FILE`), không nằm trong biến môi trường.
- HSTS, nosniff, `frame-ancestors`, CSP cho bản Web; body request tối đa 512 KB; giới hạn tần suất theo IP và tài khoản.
- Gói nội dung chỉ phát khi có token tải gói (Caddy `forward_auth`); core thì công khai.
- Cổng quản lý Swarm (2377/7946/4789) **không** được mở ra Internet.
