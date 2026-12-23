package main

import (
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config đọc hết từ biến môi trường (xem .env.example). Khóa bí mật đọc qua env() — biến thường hoặc <TÊN>_FILE.
type Config struct {
	HTTPAddr    string
	DatabaseURL string
	JWTIssuer   string
	// Token đăng nhập (gọi API) và token tải gói dùng 2 audience khác nhau: token tải gói lộ ra (log CDN, link chia sẻ)
	// cũng không gọi được API, và ngược lại.
	JWTAudience  string
	PackAudience string
	// Tên miền web được gọi API từ trình duyệt. Bản Web chạy cùng tên miền với API nên thường để trống.
	CORSOrigins []string

	AccessTTL  time.Duration
	RefreshTTL time.Duration
	PackTTL    time.Duration

	// Đứng sau reverse proxy (Caddy) thì lấy IP thật từ X-Forwarded-For.
	TrustProxy bool
	// Giới hạn yêu cầu / phút theo IP cho các API đăng nhập / đăng ký.
	RateLimitIPPerMin int

	// Tài khoản GM (chữ thường, cách nhau dấu phẩy): mua miễn phí trong Siêu Thị, hồ sơ không bị kiểm tra giới hạn.
	GMAccounts []string

	// Thư mục bản cài game: manifest.json (+ manifest.json.sig) và files/*.pck. Caddy phục vụ files/, server chỉ
	// đọc manifest. Rỗng = tắt /v1/client/manifest.
	ClientDir string

	// Khóa dùng chung giữa các server trong mạng nội bộ (= MATCHD_SECRET): server phòng gọi /internal/trade.
	// Rỗng = tắt giao dịch trực tiếp giữa người chơi.
	InternalSecret string
}

func loadConfig() Config {
	c := Config{
		HTTPAddr:          env("HTTP_ADDR", ":8080"),
		DatabaseURL:       env("DATABASE_URL", ""),
		JWTIssuer:         env("JWT_ISSUER", "bom-account"),
		JWTAudience:       env("JWT_AUDIENCE", "bom-game"),
		PackAudience:      env("PACK_AUDIENCE", "bom-pack"),
		CORSOrigins:       splitList(env("CORS_ORIGINS", "")),
		AccessTTL:         envDur("ACCESS_TTL", 15*time.Minute),
		RefreshTTL:        envDur("REFRESH_TTL", 30*24*time.Hour),
		PackTTL:           envDur("PACK_TTL", 2*time.Hour),
		TrustProxy:        env("TRUST_PROXY", "false") == "true",
		RateLimitIPPerMin: envInt("RATE_LIMIT_IP_PER_MIN", 60),
		GMAccounts:        splitList(strings.ToLower(env("GM_ACCOUNTS", ""))),
		ClientDir:         env("CLIENT_DIR", ""),
		InternalSecret:    env("MATCHD_SECRET", ""),
	}
	if c.DatabaseURL == "" {
		log.Fatal("thiếu DATABASE_URL")
	}
	return c
}

// env đọc biến môi trường k; không có thì đọc file ở k_FILE (Docker Swarm secrets gắn tại /run/secrets/...),
// để khóa bí mật không nằm trong cấu hình service (docker service inspect thấy được).
func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	if p := os.Getenv(k + "_FILE"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			log.Fatalf("đọc %s_FILE: %v", k, err)
		}
		if v := strings.TrimSpace(string(b)); v != "" {
			return v
		}
	}
	return def
}

func splitList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(k)); err == nil {
		return v
	}
	return def
}
