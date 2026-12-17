## Repo này là backend của game Bóng Nước Đại Náo (repo game: `../bom-godot`)

Server tài khoản (Go, `account/`), `docker-compose.yml` máy dev, triển khai Docker Swarm (`deploy/`) và GitHub Actions.

- Khóa bí mật chỉ ở `.env` (máy dev) hoặc `/opt/bom/secrets/` (VPS) — không commit, không đưa vào game.
- Server đọc khóa qua `env()` trong `account/config.go`: biến thường hoặc `<TÊN>_FILE` (Docker secrets).
- Khóa KÝ MANIFEST (RSA) chỉ nằm ở máy build / GitHub secret của repo game; server chỉ phát lại `manifest.json.sig`.
- Sửa API giữa game và server (`/v1/*`) thì sửa CẢ 2 repo (`scripts/net/api.gd` bên game).
- Script `.sh` chạy trên VPS: giữ LF (`.gitattributes`).
- Triển khai: `deploy/README.md`.
