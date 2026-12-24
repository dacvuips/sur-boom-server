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
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	authTimeout    = 10 * time.Second
	idleTimeout    = 60 * time.Second // client gửi {"t":"ping"} mỗi ~20 giây
	pingInterval   = 25 * time.Second
	tickInterval   = 50 * time.Millisecond // 20 nhịp/giây
	maxMsgPerSec   = 40                    // quá mức này trong 1 giây: bỏ tin (không ngắt — ngắt là người chơi văng khỏi ván)
	floodMsgPerSec = 400                   // phá thật sự: ngắt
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

// Stock: số vật phẩm trong túi đồ (hồ sơ ở server tài khoản). Chưa có hồ sơ = túi rỗng.
func (p pgNamer) Stock(id int64) (map[string]float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out := map[string]float64{}
	err := p.pool.QueryRow(ctx, `SELECT COALESCE(data->'stock', '{}'::jsonb) FROM profiles WHERE account_id = $1`, id).Scan(&out)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	return out, err
}

// Gatekeeper (tùy chọn, có khi có DATABASE_URL): token cấp trước lần đăng nhập mới nhất (session_epoch)
// hoặc tài khoản bị khóa thì không cho vào — kể cả khi server phòng vừa khởi động lại, máy cũ không đá được máy mới.
type Gatekeeper interface {
	Allowed(ctx context.Context, id int64, issued time.Time) (bool, error)
}

func (p pgNamer) Allowed(ctx context.Context, id int64, issued time.Time) (bool, error) {
	var epoch time.Time
	var status string
	if err := p.pool.QueryRow(ctx, `SELECT session_epoch, status FROM accounts WHERE id = $1`, id).Scan(&epoch, &status); err != nil {
		return false, err
	}
	return status == "active" && !issued.Before(epoch.Truncate(time.Second)), nil
}

type fallbackNamer struct{}

func (fallbackNamer) Nickname(context.Context, int64) (string, error) { return "", nil }

type server struct {
	hub     *Hub
	v       verifier
	names   Namer
	origins map[string]bool
	market  *MarketRelay // chợ / ví realtime (market.go)
	// MATCHD_SECRET: khóa dùng chung với matchd (trận theo luật game); rỗng = tắt /matchd
	matchdSecret string
	world        *WorldRelay  // bản đồ lớn chơi chung (world.go)
	trade        *TradeRelay  // giao dịch trực tiếp 2 người (trade.go)
	invites      *InviteRelay // mời bạn vào phòng (invite.go)
	gvg          *GvgRelay    // Đấu Bang Hội (gvg.go)
	guild        GuildBackend // chat hội / điểm hội ở server tài khoản (guild.go); nil = tắt
}

type inMsg struct {
	T     string            `json:"t"`
	Token string            `json:"token"`
	X     float64           `json:"x"`
	Y     float64           `json:"y"`
	Text  string            `json:"text"`
	Code  string            `json:"code"`
	Title string            `json:"title"`
	Mode  string            `json:"mode"`
	Map   string            `json:"map"`
	Max   int               `json:"max"`
	World *int              `json:"world"` // room_set: bản đồ lớn 0..2
	Team  int               `json:"team"`  // room_team
	Role  string            `json:"role"`  // room_role
	DX    int               `json:"dx"`
	DY    int               `json:"dy"`
	Look  map[string]string `json:"look"`
	Inp   map[string]any    `json:"inp"`
	To    int64             `json:"to"`    // whisper / trade_invite / room_invite: id người nhận
	OK    bool              `json:"ok"`    // trade_answer / room_invite_answer / room_ready
	Tos   []int64           `json:"tos"`   // gvg_invite
	Busy  bool              `json:"busy"`  // gvg_answer: máy tự từ chối vì đang ở trong trận
	Items []TradeGood       `json:"items"` // trade_offer
	Xu    int64             `json:"xu"`    // trade_offer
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
	id, iat, err := s.v.access(auth.Token)
	if err != nil {
		writeErr(conn, "auth", "unauthorized")
		return
	}
	if g, ok := s.names.(Gatekeeper); ok {
		if okk, err := g.Allowed(r.Context(), id, iat); err == nil && !okk {
			writeErr(conn, "auth", "replaced") // đã đăng nhập ở máy khác (hoặc bị khóa)
			conn.closeAndDrain(closeReplaced, "replaced")
			return
		}
	}
	sess := NewSession(id, s.nameOf(r.Context(), id))
	sess.Issued = iat
	if !s.hub.Connect(sess) {
		writeErr(conn, "auth", "replaced")
		conn.closeAndDrain(closeReplaced, "replaced")
		return
	}
	defer s.hub.Disconnect(sess)
	if s.trade != nil {
		defer s.trade.Leave(sess) // ngắt kết nối: huỷ giao dịch đang dở
	}
	if s.invites != nil {
		defer s.invites.Leave(sess) // ngắt kết nối: bỏ lời mời vào phòng đang chờ
	}
	if s.world != nil {
		defer s.world.Leave(sess) // ngắt kết nối: rời bản đồ lớn
	}
	if s.gvg != nil {
		defer s.gvg.Leave(sess) // ngắt kết nối: rời phòng Đấu Bang Hội (hội trưởng thì cả bên ra)
	}

	go s.writeLoop(conn, sess, done)

	window, count := time.Now(), 0
	for {
		conn.setReadDeadline(time.Now().Add(idleTimeout))
		msg, err := conn.readMessage()
		if err != nil {
			log.Printf("rooms: %d rời: %v", sess.ID, err)
			return
		}
		if now := time.Now(); now.Sub(window) >= time.Second {
			if count > maxMsgPerSec {
				log.Printf("rooms: %d gửi %d tin trong 1 giây, đã bỏ bớt", sess.ID, count)
			}
			window, count = now, 0
		}
		if count++; count > floodMsgPerSec || len(msg) > maxInboundJSON {
			log.Printf("rooms: ngắt %d: %d tin trong 1 giây, tin %d byte", sess.ID, count, len(msg))
			return
		}
		if count > maxMsgPerSec && !releasesKeys(msg) {
			continue
		}
		s.dispatch(sess, msg)
	}
}

// releasesKeys: lệnh "thả hết phím" (dir rỗng). Vẫn nhận khi đang bỏ bớt tin, kẻo nhân vật chạy mãi không dừng.
func releasesKeys(raw []byte) bool {
	var m struct {
		T   string `json:"t"`
		Inp struct {
			Dir *string `json:"dir"`
		} `json:"inp"`
	}
	return json.Unmarshal(raw, &m) == nil && (m.T == "world_input" || m.T == "minput") && m.Inp.Dir != nil && *m.Inp.Dir == ""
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
			if s.hub.Replaced(sess) { // báo máy cũ trước khi ngắt: client thôi nối lại và về màn đăng nhập
				conn.writeText([]byte(`{"t":"kicked","reason":"other_device"}`))
				if conn.sendClose(closeReplaced, "replaced") == nil {
					select { // vòng đọc kết thúc khi client trả khung đóng
					case <-done:
					case <-time.After(closeWait):
					}
				}
			}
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
	switch m.T {
	case "gvg_create", "gvg_join", "gvg_invite", "gvg_answer", "gvg_start", "world_join":
		if !s.hub.heavyOK(sess, time.Now()) {
			s.hub.Send(sess, map[string]any{"t": "error", "op": m.T, "code": "too_fast"})
			return
		}
	}
	var err error
	switch m.T {
	case "ping":
		s.hub.Send(sess, map[string]any{"t": "pong"})
		return
	case "move":
		s.hub.SetPos(sess, m.X, m.Y)
		return
	case "look":
		s.hub.SetLook(sess, m.Look)
		return
	case "chat":
		err = s.hub.Chat(sess, m.Text, time.Now())
	case "gchat": // chat hội (guild.go)
		err = s.guildChat(sess, m.Text, time.Now())
	case "whisper": // tán gẫu riêng (trade.go)
		err = s.hub.Whisper(sess, m.To, m.Text, time.Now())
	case "room_create":
		_, err = s.hub.CreateRoom(sess, m.Title, m.Mode, m.Map, m.Max)
	case "room_join":
		err = s.hub.JoinRoom(sess, strings.TrimSpace(m.Code))
	case "room_leave":
		err = s.hub.LeaveRoom(sess)
	case "room_ready": // bấm / bỏ SẴN SÀNG trong phòng chờ
		err = s.hub.SetReady(sess, m.OK)
	case "room_start":
		err = s.hub.StartMatchOn(sess, m.Map)
	case "room_set": // chủ phòng đổi bản đồ / chế độ / tên / số người
		err = s.hub.SetRoom(sess, RoomSet{Title: m.Title, Mode: m.Mode, Map: m.Map, Max: m.Max, World: m.World})
	case "room_team": // đổi đội của mình
		err = s.hub.SetTeam(sess, m.Team)
	case "room_role": // vai Anh Hùng của mình
		err = s.hub.SetRole(sess, m.Role)
	case "room_chat":
		err = s.hub.RoomChat(sess, m.Text, time.Now())
	case "input":
		err = s.hub.Input(sess, m.DX, m.DY)
	case "minput": // lệnh trong trận theo luật game (matchd)
		err = s.hub.MatchInput(sess, m.Inp)
	case "market_sub": // mở Chợ: nhận tin món mới / đã bán
		if s.market == nil {
			err = codeErr("no_market")
			break
		}
		s.market.Sub(sess)
		s.hub.Send(sess, map[string]any{"t": "market_sub", "ok": true})
		return
	case "market_unsub":
		if s.market != nil {
			s.market.Unsub(sess)
		}
		return
	default:
		if s.invites != nil {
			if ok, e := s.invites.Dispatch(sess, m.T, m); ok { // room_invite / room_invite_answer
				err = e
				break
			}
		}
		if s.trade != nil {
			if ok, e := s.trade.Dispatch(sess, m.T, m); ok { // trade_invite / answer / offer / lock / confirm / cancel
				err = e
				break
			}
		}
		if s.gvg != nil {
			if ok, e := s.gvg.Dispatch(sess, m.T, m); ok { // gvg_*
				err = e
				break
			}
		}
		if s.world != nil {
			if ok, e := s.world.Dispatch(sess, m.T, raw); ok { // world_join / world_input / world_leave
				err = e
				break
			}
		}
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

	hub := NewHub(time.Now().UnixNano())
	hub.needEngine = env("MATCHD_SECRET", "") != ""
	market := NewMarketRelay(hub)
	var names Namer = fallbackNamer{}
	if dsn := env("DATABASE_URL", ""); dsn != "" {
		pool, err := pgxpool.New(context.Background(), dsn)
		if err != nil {
			log.Fatalf("DATABASE_URL: %v", err)
		}
		names = pgNamer{pool}
		go listenMarket(context.Background(), pool, market) // tin chợ / ví từ server tài khoản (pg_notify)
	}

	s := &server{hub: hub, v: v, names: names, origins: origins, market: market, matchdSecret: env("MATCHD_SECRET", ""), world: NewWorldRelay(hub)}
	if p, ok := names.(pgNamer); ok {
		s.world.stock = p.Stock
	}
	s.trade = NewTradeRelay(hub, accountSettler(env("ACCOUNT_URL", "http://account:8080"), s.matchdSecret))
	s.invites = NewInviteRelay(hub)
	if g := newAccountGuild(env("ACCOUNT_URL", "http://account:8080"), s.matchdSecret); g != nil {
		s.guild = g
		s.gvg = NewGvgRelay(hub, s.world, g)
		hub.matchOver = func(mid string, pts map[int64]int) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := g.Points(ctx, mid, pts); err != nil {
				log.Printf("rooms: cộng điểm hội trận %s: %v", mid, err)
			}
		}
		s.gvg.points = hub.matchOver
		hub.matchEvent, s.world.event = g.EventMatch, g.EventMatch
		go g.eventOnlineLoop(hub)
	}
	go func() {
		t := time.NewTicker(tickInterval)
		defer t.Stop()
		for range t.C {
			s.hub.Tick(tickInterval.Seconds())
			s.trade.Sweep()   // lời mời giao dịch quá hạn
			s.invites.Sweep() // lời mời vào phòng quá hạn
			if s.gvg != nil {
				s.gvg.Sweep()
			}
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /ws", s.serveWS)
	mux.HandleFunc("GET /matchd", s.serveMatchd) // nội bộ: Caddy không chuyển tiếp đường này
	mux.HandleFunc("GET /worldd", s.serveWorldd) // nội bộ: bản đồ lớn chơi chung (world.go)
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
