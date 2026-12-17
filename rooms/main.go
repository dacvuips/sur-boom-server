// Máy chủ phòng & sảnh realtime (giai đoạn 1) cho Bóng Nước Đại Náo.
// (Các file khác trong thư mục này cùng package main.)
package main

//
// Giao thức: WebSocket tại /ws, mỗi tin là một đối tượng JSON {"t": "<loại>", ...}. Tin đầu tiên PHẢI là
// {"t":"auth","token":"<access token từ /v1/auth/*>"}; quá 10 giây hoặc sai token thì đóng kết nối.
// Chi tiết các loại tin: xem docs/REALTIME.md (repo game) và hub.go / match.go.
//
// Cấu hình (biến môi trường, hoặc <TÊN>_FILE như account/):
//   ROOMS_ADDR      mặc định :8090
//   JWT_PUBLIC_KEYS "kid:base64,..." — khóa CÔNG KHAI của account (không có khóa ký ở đây)
//   JWT_ISSUER      mặc định bom-account
//   JWT_AUDIENCE    mặc định bom-game
//   ROOMS_ORIGINS   danh sách Origin trình duyệt được phép (phân cách bằng dấu phẩy); yêu cầu không có Origin (APK) luôn được nhận
//   DATABASE_URL    (tùy chọn) đọc biệt danh từ bảng accounts; thiếu thì hiển thị "Khách"

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	authTimeout    = 10 * time.Second
	idleTimeout    = 60 * time.Second // client gửi {"t":"ping"} mỗi ~20 giây
	pingInterval   = 25 * time.Second
	tickInterval   = 50 * time.Millisecond // 20 nhịp/giây
	maxMsgPerSec   = 40
	fallbackName   = "Khách"
	maxInboundJSON = maxMessage
)

type Namer interface {
	Nickname(ctx context.Context, id int64) (string, error)
}

type pgNamer struct{ pool *pgxpool.Pool }

func (p pgNamer) Nickname(ctx context.Context, id int64) (string, error) {
	var n string
	err := p.pool.QueryRow(ctx, `SELECT COALESCE(nickname, username) FROM accounts WHERE id = $1`, id).Scan(&n)
	return n, err
}

type fallbackNamer struct{}

func (fallbackNamer) Nickname(context.Context, int64) (string, error) { return "", nil }

type server struct {
	hub     *Hub
	v       verifier
	names   Namer
	origins map[string]bool
}

type inMsg struct {
	T     string  `json:"t"`
	Token string  `json:"token"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Text  string  `json:"text"`
	Code  string  `json:"code"`
	Title string  `json:"title"`
	Mode  string  `json:"mode"`
	Map   string  `json:"map"`
	Max   int     `json:"max"`
	DX    int     `json:"dx"`
	DY    int     `json:"dy"`
}

func (s *server) nameOf(ctx context.Context, id int64) string {
	n, err := s.names.Nickname(ctx, id)
	n = cleanText(n, maxNameRunes)
	if err != nil || n == "" {
		return fallbackName
	}
	return n
}

func (s *server) serveWS(w http.ResponseWriter, r *http.Request) {
	if o := r.Header.Get("Origin"); o != "" && !s.origins[o] {
		http.Error(w, "origin không được phép", http.StatusForbidden)
		return
	}
	conn, err := wsUpgrade(w, r)
	if err != nil {
		return
	}
	done := make(chan struct{})
	defer close(done)
	defer conn.close()

	conn.setReadDeadline(time.Now().Add(authTimeout))
	first, err := conn.readMessage()
	if err != nil {
		return
	}
	var auth inMsg
	if json.Unmarshal(first, &auth) != nil || auth.T != "auth" {
		writeErr(conn, "auth", "need_auth")
		return
	}
	id, err := s.v.accountID(auth.Token)
	if err != nil {
		writeErr(conn, "auth", "unauthorized")
		return
	}
	sess := NewSession(id, s.nameOf(r.Context(), id))
	s.hub.Connect(sess)
	defer s.hub.Disconnect(sess)

	go s.writeLoop(conn, sess, done)

	window, count := time.Now(), 0
	for {
		conn.setReadDeadline(time.Now().Add(idleTimeout))
		msg, err := conn.readMessage()
		if err != nil {
			return
		}
		if now := time.Now(); now.Sub(window) >= time.Second {
			window, count = now, 0
		}
		if count++; count > maxMsgPerSec || len(msg) > maxInboundJSON {
			return
		}
		s.dispatch(sess, msg)
	}
}

// writeLoop là goroutine duy nhất ghi tin hub -> client (ngoài pong/close trực tiếp của wsConn).
func (s *server) writeLoop(conn *wsConn, sess *Session, done <-chan struct{}) {
	ping := time.NewTicker(pingInterval)
	defer ping.Stop()
	for {
		select {
		case b := <-sess.Out():
			if conn.writeText(b) != nil {
				return
			}
		case <-ping.C:
			if conn.writeFrame(opPing, nil) != nil {
				return
			}
		case <-sess.Kicked():
			conn.close() // ngắt: đăng nhập ở máy khác hoặc đọc chậm
			return
		case <-done:
			return
		}
	}
}

func (s *server) dispatch(sess *Session, raw []byte) {
	var m inMsg
	if err := json.Unmarshal(raw, &m); err != nil {
		s.hub.Send(sess, map[string]any{"t": "error", "op": "?", "code": "bad_json"})
		return
	}
	var err error
	switch m.T {
	case "ping":
		s.hub.Send(sess, map[string]any{"t": "pong"})
		return
	case "move":
		s.hub.SetPos(sess, m.X, m.Y)
		return
	case "chat":
		err = s.hub.Chat(sess, m.Text, time.Now())
	case "room_create":
		_, err = s.hub.CreateRoom(sess, m.Title, m.Mode, m.Map, m.Max)
	case "room_join":
		err = s.hub.JoinRoom(sess, strings.TrimSpace(m.Code))
	case "room_leave":
		err = s.hub.LeaveRoom(sess)
	case "room_start":
		err = s.hub.StartMatch(sess)
	case "input":
		err = s.hub.Input(sess, m.DX, m.DY)
	default:
		err = codeErr("unknown_type")
	}
	if err != nil {
		s.hub.Send(sess, map[string]any{"t": "error", "op": m.T, "code": err.Error()})
	}
}

func writeErr(conn *wsConn, op, code string) {
	b, _ := json.Marshal(map[string]any{"t": "error", "op": op, "code": code})
	_ = conn.writeText(b)
}

func main() {
	keys, err := parsePublicKeys(env("JWT_PUBLIC_KEYS", ""))
	if err != nil {
		log.Fatalf("JWT_PUBLIC_KEYS: %v", err)
	}
	v := verifier{keys: keys, issuer: env("JWT_ISSUER", "bom-account"), audience: env("JWT_AUDIENCE", "bom-game")}

	origins := map[string]bool{}
	for _, o := range strings.Split(env("ROOMS_ORIGINS", "https://boom.jx1lite.site"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			origins[o] = true
		}
	}

	var names Namer = fallbackNamer{}
	if dsn := env("DATABASE_URL", ""); dsn != "" {
		pool, err := pgxpool.New(context.Background(), dsn)
		if err != nil {
			log.Fatalf("DATABASE_URL: %v", err)
		}
		names = pgNamer{pool}
	}

	s := &server{hub: NewHub(time.Now().UnixNano()), v: v, names: names, origins: origins}
	go func() {
		t := time.NewTicker(tickInterval)
		defer t.Stop()
		for range t.C {
			s.hub.Tick(tickInterval.Seconds())
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /ws", s.serveWS)
	srv := &http.Server{Addr: env("ROOMS_ADDR", ":8090"), Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("rooms: lắng nghe %s", srv.Addr)
	log.Fatal(srv.ListenAndServe())
}

// env: biến thường hoặc <TÊN>_FILE (Docker secrets), giống account/config.go.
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
