// Server tài khoản Bóng Nước Đại Náo: đăng ký / đăng nhập (argon2id + pepper, JWT Ed25519, refresh token xoay vòng),
// hồ sơ người chơi (có kiểm tra gian lận), phát manifest bản cài + cấp quyền tải gói nội dung.
// Không giữ trạng thái trong RAM ngoài rate limit.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type server struct {
	cfg      Config
	keys     *keyring
	db       *pgxpool.Pool
	ipRL     *rateLimiter // mọi API đăng nhập / đăng ký / refresh theo IP
	regRL    *rateLimiter // đăng ký theo IP
	userRL   *rateLimiter // đăng nhập theo tên tài khoản (chống dò mật khẩu từ nhiều IP)
	saveRL   *rateLimiter // lưu hồ sơ theo tài khoản
	shopRL   *rateLimiter // mua / bán / chợ theo tài khoản
	apiRL    *rateLimiter // mọi API cần đăng nhập, theo tài khoản (chặn hỏi bảng xếp hạng / danh sách dồn dập)
	nagRL    *rateLimiter // việc làm hiện thông báo trên máy người khác: mời kết bạn, ngỏ lời
	manifest manifestCache
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "genkeys" {
		genKeys()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" { // HEALTHCHECK trong image distroless (không có curl/wget)
		os.Exit(healthcheck())
	}
	cfg := loadConfig()
	keys := loadKeyring()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := openDB(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("kết nối database: %v", err)
	}
	defer db.Close()
	if err := migrate(ctx, db); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	go cleanupSessions(ctx, db)

	s := &server{
		cfg:    cfg,
		keys:   keys,
		db:     db,
		ipRL:   newRateLimiter(cfg.RateLimitIPPerMin, max(20, cfg.RateLimitIPPerMin/2)),
		regRL:  newRateLimiter(5, 5),
		userRL: newRateLimiter(10, 5),
		saveRL: newRateLimiter(30, 10),
		shopRL: newRateLimiter(120, 30),
		apiRL:  newRateLimiter(300, 100),
		nagRL:  newRateLimiter(10, 10),
	}
	go s.expireLoop(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("POST /v1/auth/register", wrap(s.handleRegister))
	mux.HandleFunc("POST /v1/auth/login", wrap(s.handleLogin))
	mux.HandleFunc("POST /v1/auth/refresh", wrap(s.handleRefresh))
	mux.HandleFunc("POST /v1/auth/logout", wrap(s.handleLogout))
	mux.HandleFunc("GET /v1/account/me", wrap(s.handleMe))
	mux.HandleFunc("POST /v1/account/identity", wrap(s.handleIdentity))
	mux.HandleFunc("GET /v1/profile", wrap(s.handleGetProfile))
	mux.HandleFunc("PUT /v1/profile", wrap(s.handlePutProfile))
	// Siêu Thị / ví / Chợ: server giữ tiền và đồ (shop.go, market.go)
	mux.HandleFunc("POST /v1/shop/buy", wrap(s.handleShopBuy))
	mux.HandleFunc("POST /v1/shop/sell", wrap(s.handleShopSell))
	mux.HandleFunc("POST /v1/wallet/exchange", wrap(s.handleExchange))
	mux.HandleFunc("POST /v1/wallet/topup", wrap(s.handleTopup))
	mux.HandleFunc("GET /v1/market", wrap(s.handleMarket))
	mux.HandleFunc("POST /v1/market/post", wrap(s.handleMarketPost))
	mux.HandleFunc("POST /v1/market/cancel", wrap(s.handleMarketCancel))
	mux.HandleFunc("POST /v1/market/buy", wrap(s.handleMarketBuy))
	mux.HandleFunc("POST /v1/market/claim", wrap(s.handleMarketClaim))
	mux.HandleFunc("POST /v1/market/title", wrap(s.handleMarketTitle))
	mux.HandleFunc("GET /v1/friends", wrap(s.handleFriends))
	mux.HandleFunc("POST /v1/friends/add", wrap(s.handleFriendAdd))
	mux.HandleFunc("POST /v1/friends/answer", wrap(s.handleFriendAnswer))
	mux.HandleFunc("POST /v1/friends/remove", wrap(s.handleFriendRemove))
	s.routeGuild(mux) // Hội: /v1/guild/*, /internal/guild/* (guild.go)
	s.routeEvent(mux) // Event: /v1/event/*, /internal/event/* (event.go)
	mux.HandleFunc("POST /v1/client/pack-token", wrap(s.handlePackToken))
	if cfg.ClientDir != "" {
		mux.HandleFunc("GET /v1/client/manifest", wrap(s.handleClientManifest))
	}
	// Chỉ Caddy gọi (Caddyfile chặn /internal/* từ ngoài).
	mux.HandleFunc("GET /internal/authz/pack", s.handlePackAuthz)
	mux.HandleFunc("POST /internal/trade", wrap(s.handleInternalTrade)) // server phòng: chốt giao dịch 2 người (trade.go)

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           securityHeaders(cors(cfg.CORSOrigins, mux)),
		MaxHeaderBytes:    8 << 10,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()
	log.Printf("account server lắng nghe %s", cfg.HTTPAddr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// cleanupSessions xoá phiên đã hết hạn quá 7 ngày (giữ ít lâu để phát hiện token cũ bị dùng lại).
func cleanupSessions(ctx context.Context, db *pgxpool.Pool) {
	t := time.NewTicker(6 * time.Hour)
	defer t.Stop()
	for {
		if _, err := db.Exec(ctx, `DELETE FROM sessions WHERE expires_at < now() - interval '7 days'`); err != nil && ctx.Err() == nil {
			log.Printf("dọn phiên cũ: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func healthcheck() int {
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" || addr[0] == ':' {
		addr = "127.0.0.1" + addr
		if addr == "127.0.0.1" {
			addr += ":8080"
		}
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + addr + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
