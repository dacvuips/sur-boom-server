package main

// Hub giữ toàn bộ trạng thái realtime trong RAM: người online (một tài khoản một kết nối), sảnh (vị trí + chat),
// phòng (tối đa maxRoomSize người) và trận do server giữ. Mọi thay đổi đi qua một khóa; gửi tin là không chặn —
// client nào đọc chậm bị ngắt (tránh một người kéo nghẽn cả sảnh).

import (
	"encoding/json"
	"math"
	"math/rand"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxRoomSize   = 4   // yêu cầu: tối đa 4 người mỗi phòng
	maxTitleRunes = 40  // tên phòng
	maxChatRunes  = 120 // chat sảnh
	maxNameRunes  = 24  // tên hiển thị (nếu database trả dài hơn)
	outBuffer     = 64  // tin chờ gửi cho mỗi kết nối
	chatInterval  = time.Second
)

var idPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,23}$`)

// Lỗi trả cho client dưới dạng mã ổn định (client dịch hiển thị).
type codeErr string

func (e codeErr) Error() string { return string(e) }

const (
	errNotFound    codeErr = "not_found"
	errFull        codeErr = "full"
	errPlaying     codeErr = "playing"
	errInRoom      codeErr = "in_room"
	errNotInRoom   codeErr = "not_in_room"
	errNotHost     codeErr = "not_host"
	errBadInput    codeErr = "bad_input"
	errChatFast    codeErr = "chat_too_fast"
	errEmptyChat   codeErr = "empty_chat"
	errBadRoom     codeErr = "bad_room"
	errNoPlayers   codeErr = "no_players"
	errAlreadyLive codeErr = "already_playing"
)

// Session: một kết nối WebSocket đã xác thực.
type Session struct {
	ID       int64
	Name     string
	X, Y     float64 // vị trí trong sảnh, chuẩn hoá 0..1
	Room     *Room   // nil = đang ở sảnh
	out      chan []byte
	kicked   chan struct{}
	kickOnce sync.Once
	lastChat time.Time
}

func NewSession(id int64, name string) *Session {
	return &Session{ID: id, Name: name, X: 0.5, Y: 0.5, out: make(chan []byte, outBuffer), kicked: make(chan struct{})}
}

// Out trả kênh tin đi để vòng ghi của kết nối đọc.
func (s *Session) Out() <-chan []byte { return s.out }

// Kicked đóng khi phiên bị ngắt (đăng nhập ở máy khác, đọc chậm, hoặc máy chủ dừng).
func (s *Session) Kicked() <-chan struct{} { return s.kicked }

func (s *Session) kick() { s.kickOnce.Do(func() { close(s.kicked) }) }

// Room: một phòng chờ/đang chơi. Host là người tạo hoặc người được chuyển quyền khi host rời phòng.
type Room struct {
	Code    string
	Title   string
	Mode    string
	Map     string
	Max     int
	Host    int64
	Members []*Session
	Playing bool
	match   *match
}

type Hub struct {
	mu        sync.Mutex
	sessions  map[int64]*Session
	rooms     map[string]*Room
	rng       *rand.Rand
	hallDirty bool
	tickCount int
}

func NewHub(seed int64) *Hub {
	return &Hub{sessions: map[int64]*Session{}, rooms: map[string]*Room{}, rng: rand.New(rand.NewSource(seed))}
}

// ---------------------------------------------------------------- gửi tin

func (h *Hub) sendLocked(s *Session, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	select {
	case s.out <- b:
	default:
		s.kick() // đọc chậm: ngắt để không chặn các người khác
	}
}

// Send gửi riêng một tin cho một phiên (ví dụ lỗi trả về người gửi).
func (h *Hub) Send(s *Session, v any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sendLocked(s, v)
}

func (h *Hub) broadcastLocked(to []*Session, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	for _, s := range to {
		select {
		case s.out <- b:
		default:
			s.kick()
		}
	}
}

// ---------------------------------------------------------------- kết nối

// Connect đăng ký phiên. Cùng tài khoản đăng nhập lần nữa: phiên cũ bị ngắt và rời phòng (một người một sảnh).
func (h *Hub) Connect(s *Session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if old := h.sessions[s.ID]; old != nil && old != s {
		h.leaveLocked(old)
		old.kick()
	}
	h.sessions[s.ID] = s
	h.sendLocked(s, map[string]any{"t": "welcome", "id": s.ID, "name": s.Name})
	h.hallDirty = true
}

// Disconnect gỡ phiên khỏi sảnh/phòng khi kết nối đóng.
func (h *Hub) Disconnect(s *Session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.ID] == s {
		h.leaveLocked(s)
		delete(h.sessions, s.ID)
		h.hallDirty = true
	}
	s.kick()
}

// ---------------------------------------------------------------- sảnh

// SetPos cập nhật vị trí trong sảnh (đã chuẩn hoá 0..1). Gửi cho mọi người theo nhịp Tick, không gửi ngay từng bước.
func (h *Hub) SetPos(s *Session, x, y float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if math.IsNaN(x) || math.IsNaN(y) {
		return
	}
	s.X = clamp01(x)
	s.Y = clamp01(y)
	h.hallDirty = true
}

// Chat gửi tin cho mọi người đang ở sảnh. Giới hạn 1 tin/giây mỗi người.
func (h *Hub) Chat(s *Session, text string, now time.Time) error {
	text = cleanText(text, maxChatRunes)
	if text == "" {
		return errEmptyChat
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if now.Sub(s.lastChat) < chatInterval {
		return errChatFast
	}
	s.lastChat = now
	var to []*Session
	for _, o := range h.sessions {
		if o.Room == nil {
			to = append(to, o)
		}
	}
	h.broadcastLocked(to, map[string]any{"t": "chat", "from": s.ID, "name": s.Name, "text": text})
	return nil
}

func (h *Hub) hallSnapshotLocked() map[string]any {
	players := make([]map[string]any, 0, len(h.sessions))
	for _, s := range h.sessions {
		code := ""
		if s.Room != nil {
			code = s.Room.Code
		}
		players = append(players, map[string]any{"id": s.ID, "name": s.Name, "x": round2(s.X), "y": round2(s.Y), "room": code})
	}
	rooms := make([]map[string]any, 0, len(h.rooms))
	for _, r := range h.rooms {
		rooms = append(rooms, roomSummary(r))
	}
	return map[string]any{"t": "hall", "players": players, "rooms": rooms}
}

// ---------------------------------------------------------------- phòng

func roomSummary(r *Room) map[string]any {
	return map[string]any{"code": r.Code, "title": r.Title, "mode": r.Mode, "map": r.Map, "max": r.Max,
		"count": len(r.Members), "host": r.Host, "playing": r.Playing}
}

func (h *Hub) roomStateLocked(r *Room) map[string]any {
	members := make([]map[string]any, 0, len(r.Members))
	for _, m := range r.Members {
		members = append(members, map[string]any{"id": m.ID, "name": m.Name, "host": m.ID == r.Host})
	}
	st := roomSummary(r)
	st["members"] = members
	return st
}

func (h *Hub) broadcastRoomLocked(r *Room) {
	h.broadcastLocked(r.Members, map[string]any{"t": "room", "room": h.roomStateLocked(r)})
	h.hallDirty = true
}

func (h *Hub) newCodeLocked() string {
	for i := 0; i < 100; i++ {
		c := []byte("000000")
		n := h.rng.Intn(900000) + 100000
		for j := 5; j >= 0; j-- {
			c[j] = byte('0' + n%10)
			n /= 10
		}
		if _, used := h.rooms[string(c)]; !used {
			return string(c)
		}
	}
	panic("hết mã phòng")
}

// CreateRoom: người đang ở sảnh tạo phòng mới và thành host.
func (h *Hub) CreateRoom(s *Session, title, mode, mapID string, max int) (string, error) {
	if !idPattern.MatchString(mode) || !idPattern.MatchString(mapID) || max < 2 || max > maxRoomSize {
		return "", errBadRoom
	}
	title = cleanText(title, maxTitleRunes)
	if title == "" {
		title = s.Name
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.ID] != s {
		return "", errNotFound
	}
	if s.Room != nil {
		return "", errInRoom
	}
	r := &Room{Code: h.newCodeLocked(), Title: title, Mode: mode, Map: mapID, Max: max, Host: s.ID, Members: []*Session{s}}
	h.rooms[r.Code] = r
	s.Room = r
	h.broadcastRoomLocked(r)
	return r.Code, nil
}

// JoinRoom: vào phòng theo mã. Không vào được khi đang chơi, đã đủ người, hoặc đang ở phòng khác.
func (h *Hub) JoinRoom(s *Session, code string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.ID] != s {
		return errNotFound
	}
	if s.Room != nil {
		return errInRoom
	}
	r := h.rooms[code]
	switch {
	case r == nil:
		return errNotFound
	case r.Playing:
		return errPlaying
	case len(r.Members) >= r.Max:
		return errFull
	}
	r.Members = append(r.Members, s)
	s.Room = r
	h.broadcastRoomLocked(r)
	return nil
}

// LeaveRoom: rời phòng về sảnh. Host rời thì chuyển quyền cho người vào trước; phòng trống thì xoá.
func (h *Hub) LeaveRoom(s *Session) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.Room == nil {
		return errNotInRoom
	}
	h.leaveLocked(s)
	h.hallDirty = true
	return nil
}

func (h *Hub) leaveLocked(s *Session) {
	r := s.Room
	if r == nil {
		return
	}
	s.Room = nil
	for i, m := range r.Members {
		if m == s {
			r.Members = append(r.Members[:i:i], r.Members[i+1:]...)
			break
		}
	}
	if r.match != nil {
		r.match.drop(s.ID)
	}
	if len(r.Members) == 0 {
		delete(h.rooms, r.Code)
		r.Playing = false
		r.match = nil
		return
	}
	if r.Host == s.ID {
		r.Host = r.Members[0].ID
	}
	h.broadcastRoomLocked(r)
}

// StartMatch: host bắt đầu trận. Trận chạy trên server; client chỉ gửi hướng đi (Input).
func (h *Hub) StartMatch(s *Session) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := s.Room
	if r == nil {
		return errNotInRoom
	}
	if r.Host != s.ID {
		return errNotHost
	}
	if r.Playing {
		return errAlreadyLive
	}
	if len(r.Members) == 0 {
		return errNoPlayers
	}
	r.match = newMatch(r.Members)
	r.Playing = true
	h.broadcastLocked(r.Members, map[string]any{"t": "match_start", "room": r.Code, "mode": r.Mode, "map": r.Map,
		"w": matchW, "h": matchH, "players": r.match.snapshot()["players"]})
	h.broadcastRoomLocked(r)
	return nil
}

// Input: hướng đi của người chơi trong trận (dx, dy ∈ {-1,0,1}). Server quyết định vị trí.
func (h *Hub) Input(s *Session, dx, dy int) error {
	if dx < -1 || dx > 1 || dy < -1 || dy > 1 {
		return errBadInput
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	r := s.Room
	if r == nil || !r.Playing || r.match == nil {
		return errNotInRoom
	}
	r.match.setDir(s.ID, dx, dy)
	return nil
}

// Tick: gọi đều ~20 lần/giây. Bước trận đang chạy, gửi trạng thái; mỗi 5 nhịp gửi lại sảnh nếu có thay đổi.
func (h *Hub) Tick(dt float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.rooms {
		if !r.Playing || r.match == nil {
			continue
		}
		r.match.step(dt)
		h.broadcastLocked(r.Members, r.match.snapshot())
	}
	h.tickCount++
	if h.hallDirty && h.tickCount%5 == 0 {
		h.hallDirty = false
		snap := h.hallSnapshotLocked()
		to := make([]*Session, 0, len(h.sessions))
		for _, s := range h.sessions {
			to = append(to, s)
		}
		h.broadcastLocked(to, snap)
	}
}

// ---------------------------------------------------------------- tiện ích

func clamp01(v float64) float64 { return math.Max(0, math.Min(1, v)) }

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// cleanText: bỏ ký tự điều khiển, gọn khoảng trắng, cắt theo số ký tự (không cắt giữa ký tự UTF-8).
func cleanText(s string, maxRunes int) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(out) > maxRunes {
		out = string([]rune(out)[:maxRunes])
	}
	return out
}
