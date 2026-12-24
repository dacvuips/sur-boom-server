package main

// Hub giữ toàn bộ trạng thái realtime trong RAM: người online (một tài khoản một kết nối), sảnh (vị trí + chat),
// phòng (tối đa maxRoomSize người) và trận do server giữ. Mọi thay đổi đi qua một khóa; gửi tin là không chặn —
// client nào đọc chậm bị ngắt (tránh một người kéo nghẽn cả sảnh).

import (
	"encoding/json"
	"log"
	"maps"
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
	maxTeams      = 8 // số màu đội (Modes.TEAMS của game)
	maxWorldMap   = 2 // bản đồ lớn: 0 = tự động, 1, 2
	randomMap     = "random"
	maxRoomSize   = 4   // yêu cầu: tối đa 4 người mỗi phòng
	maxTitleRunes = 40  // tên phòng
	maxChatRunes  = 120 // chat sảnh
	maxNameRunes  = 24  // tên hiển thị (nếu database trả dài hơn)
	outBuffer     = 256 // tin chờ gửi cho mỗi kết nối: ~17 giây trạng thái trận (15 tin/giây) khi mạng điện thoại khựng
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
	errTooSmall    codeErr = "room_too_small" // giảm số người tối đa xuống dưới số người đang ở trong phòng
)

// Session: một kết nối WebSocket đã xác thực.
type Session struct {
	ID             int64
	Name           string
	X, Y           float64 // vị trí trong sảnh, chuẩn hoá 0..1
	Room           *Room   // nil = đang ở sảnh
	out            chan []byte
	kicked         chan struct{}
	kickOnce       sync.Once
	lastChat       time.Time
	lastGChat      time.Time // tin chat hội gần nhất (guild.go)
	lastInvite     time.Time // lời mời giao dịch gần nhất (trade.go: chống mời dồn dập)
	lastRoomInvite time.Time // lời mời vào phòng gần nhất (invite.go)
	heavy          float64   // lượt còn lại của việc nặng (heavyOK)
	heavyAt        time.Time
	Look           map[string]string // ngoại hình trong sảnh: "char" + đồ đang mặc (slot -> mã món), do client gửi
	Role           string            // vai Anh Hùng: "warrior" / "mage" (rỗng = warrior), giữ suốt phiên
	Issued         time.Time         // iat của access token; máy đăng nhập sau có iat mới hơn
	gvg            string            // mã phòng Đấu Bang Hội đang ở (gvg.go), rỗng = không
	replaced       bool              // bị máy khác (cùng tài khoản) đăng nhập đè
}

func NewSession(id int64, name string) *Session {
	return &Session{ID: id, Name: name, X: 0.5, Y: 0.5, out: make(chan []byte, outBuffer), kicked: make(chan struct{})}
}

// Out trả kênh tin đi để vòng ghi của kết nối đọc.
func (s *Session) Out() <-chan []byte { return s.out }

// Kicked đóng khi phiên bị ngắt (đăng nhập ở máy khác, đọc chậm, hoặc máy chủ dừng).
func (s *Session) Kicked() <-chan struct{} { return s.kicked }

func (s *Session) kick() { s.kickOnce.Do(func() { close(s.kicked) }) }

// Replaced: phiên bị ngắt vì cùng tài khoản vừa vào từ máy khác (đọc sau khi Kicked đóng).
func (h *Hub) Replaced(s *Session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return s.replaced
}

// Room: một phòng chờ/đang chơi. Host là người tạo hoặc người được chuyển quyền khi host rời phòng.
type Room struct {
	Code    string
	Title   string
	Mode    string
	Map     string // mã bản đồ, hoặc randomMap (máy chủ phòng bốc bản đồ lúc bắt đầu)
	World   int    // chế độ bản đồ lớn: 0 = tự động, 1, 2
	Max     int
	Host    int64
	Members []*Session
	Playing bool
	ready   map[int64]bool // ai đã bấm SẴN SÀNG (chỉ để hiện cho cả phòng); vào trận thì xoá
	teams   map[int64]int  // đội từng người 0..maxTeams-1; chế độ 2 đội: chẵn = Đỏ, lẻ = Xanh (match_server.gd room_team)
	match   *match
	// trận theo luật game (matchd): mã trận, chỗ của từng người
	netMatch bool
	mid      string
	slots    map[int64]int
}

type Hub struct {
	mu         sync.Mutex
	sessions   map[int64]*Session
	rooms      map[string]*Room
	rng        *rand.Rand
	hallDirty  bool
	tickCount  int
	engine     EngineLink // matchd (nil = chưa nối: dùng trận thử đơn giản)
	needEngine bool       // server có cấu hình matchd: matchd chưa nối thì báo no_engine, không chạy trận thử
	matchSeq   int
	latest     map[int64]time.Time // iat mới nhất đã vào của mỗi tài khoản: token cũ hơn = máy cũ, không cho nối lại
	// matchOver (tùy chọn): trận matchd kết thúc -> điểm hội từng người (guild.go). Gọi trong goroutine riêng.
	matchOver func(mid string, pts map[int64]int)
	// matchEvent (tùy chọn): số liệu trận cho điểm danh / nhiệm vụ (event.go). Gọi trong goroutine riêng.
	matchEvent func(e eventMatch)
}

func NewHub(seed int64) *Hub {
	return &Hub{sessions: map[int64]*Session{}, rooms: map[string]*Room{}, rng: rand.New(rand.NewSource(seed)), latest: map[int64]time.Time{}}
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
		s.kickOnce.Do(func() { // đọc chậm: ngắt để không chặn các người khác
			log.Printf("rooms: ngắt %d: đọc chậm, đầy %d tin chờ", s.ID, outBuffer)
			close(s.kicked)
		})
	}
}

// heavyOK: việc phải hỏi server tài khoản / database (phòng hội, vào bản đồ lớn): liền tay heavyBurst lần, sau đó 1 lần/giây.
// Không có mức này thì một máy gửi 40 tin/giây là 40 truy vấn/giây.
const heavyBurst = 8

func (h *Hub) heavyOK(s *Session, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.heavyAt.IsZero() {
		s.heavy = heavyBurst
	} else {
		s.heavy = math.Min(heavyBurst, s.heavy+now.Sub(s.heavyAt).Seconds())
	}
	s.heavyAt = now
	if s.heavy < 1 {
		return false
	}
	s.heavy--
	return true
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
// Trả false (không nhận) khi token cấp trước lần vào mới nhất của tài khoản: máy cũ đã bị máy khác đăng nhập đè,
// không được nối lại để đá ngược máy mới.
func (h *Hub) Connect(s *Session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if last, ok := h.latest[s.ID]; ok && s.Issued.Before(last) {
		return false
	}
	if s.Issued.After(h.latest[s.ID]) {
		h.latest[s.ID] = s.Issued
	}
	if old := h.sessions[s.ID]; old != nil && old != s {
		h.leaveLocked(old)
		old.replaced = true
		old.kick()
	}
	h.sessions[s.ID] = s
	h.sendLocked(s, map[string]any{"t": "welcome", "id": s.ID, "name": s.Name})
	h.hallDirty = true
	return true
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
		} else if s.gvg != "" {
			code = s.gvg
		}
		players = append(players, map[string]any{"id": s.ID, "name": s.Name, "x": round4(s.X), "y": round4(s.Y), "room": code, "look": s.Look})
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
		"world": r.World, "count": len(r.Members), "host": r.Host, "playing": r.Playing}
}

func (h *Hub) roomStateLocked(r *Room) map[string]any {
	members := make([]map[string]any, 0, len(r.Members))
	for _, m := range r.Members {
		members = append(members, map[string]any{"id": m.ID, "name": m.Name, "host": m.ID == r.Host, "char": m.Look["char"], "look": m.Look, "role": m.heroRole(), "ready": r.ready[m.ID], "team": r.teams[m.ID]})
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
	if !idPattern.MatchString(mode) || !idPattern.MatchString(mapID) || max < 1 || // 1: đi bản đồ lớn một mình
		max > maxRoomSize {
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
	if s.Room != nil || s.gvg != "" {
		return "", errInRoom
	}
	r := &Room{Code: h.newCodeLocked(), Title: title, Mode: mode, Map: mapID, Max: max, Host: s.ID, Members: []*Session{s}}
	h.rooms[r.Code] = r
	s.Room = r
	r.seat(s)
	h.broadcastRoomLocked(r)
	return r.Code, nil
}

// JoinRoom: vào phòng theo mã. Không vào được khi đang chơi, đã đủ người, hoặc đang ở phòng khác.
// RoomBriefOf: phòng của s dưới dạng tóm tắt (nil = đang ở sảnh). Dùng cho lời mời vào phòng (invite.go).
func (h *Hub) RoomBriefOf(s *Session) map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := s.Room
	if r == nil {
		return nil
	}
	return map[string]any{"code": r.Code, "title": r.Title, "mode": r.Mode, "map": r.Map,
		"count": len(r.Members), "max": r.Max, "playing": r.Playing}
}

func (h *Hub) JoinRoom(s *Session, code string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.ID] != s {
		return errNotFound
	}
	if s.Room != nil || s.gvg != "" {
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
	r.seat(s)
	h.broadcastRoomLocked(r)
	return nil
}

// SetReady: người trong phòng bấm / bỏ SẴN SÀNG. Báo cả phòng khi có đổi. Đang chơi hoặc là chủ phòng thì không tính.
func (h *Hub) SetReady(s *Session, on bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := s.Room
	if r == nil {
		return errNotInRoom
	}
	if r.Playing {
		return errPlaying
	}
	if r.Host == s.ID || r.ready[s.ID] == on {
		return nil
	}
	if r.ready == nil {
		r.ready = map[int64]bool{}
	}
	r.ready[s.ID] = on
	h.broadcastLocked(r.Members, map[string]any{"t": "room", "room": h.roomStateLocked(r)})
	return nil
}

// seat: người mới vào nhận đội còn trống nhỏ nhất (đấu tự do mỗi người một màu, chế độ 2 đội tự chia đều).
func (r *Room) seat(s *Session) {
	if r.teams == nil {
		r.teams = map[int64]int{}
	}
	used := map[int]bool{}
	for id, t := range r.teams {
		if id != s.ID {
			used[t] = true
		}
	}
	t := 0
	for used[t] {
		t++
	}
	r.teams[s.ID] = t
}

// SetTeam: đổi đội của CHÍNH MÌNH trong phòng chờ.
func (h *Hub) SetTeam(s *Session, team int) error {
	if team < 0 || team >= maxTeams {
		return errBadInput
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	r := s.Room
	if r == nil {
		return errNotInRoom
	}
	if r.Playing {
		return errPlaying
	}
	if r.teams[s.ID] == team {
		return nil
	}
	r.teams[s.ID] = team
	h.broadcastLocked(r.Members, map[string]any{"t": "room", "room": h.roomStateLocked(r)})
	return nil
}

func (s *Session) heroRole() string {
	if s.Role == "" {
		return "warrior"
	}
	return s.Role
}

// SetRole: chọn vai Anh Hùng của mình; đang trong phòng thì cả phòng thấy. Trận đang chạy giữ vai cũ.
func (h *Hub) SetRole(s *Session, role string) error {
	if role != "warrior" && role != "mage" {
		return errBadInput
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	changed := s.heroRole() != role
	s.Role = role
	if r := s.Room; r != nil && changed {
		h.broadcastLocked(r.Members, map[string]any{"t": "room", "room": h.roomStateLocked(r)})
	}
	return nil
}

// RoomSet: thông tin phòng chủ phòng muốn đổi. Trống / 0 / nil = giữ nguyên.
type RoomSet struct {
	Title, Mode, Map string
	Max              int
	World            *int
}

// SetRoom: chủ phòng đổi bản đồ, chế độ, tên, số người. Sai một mục thì không đổi mục nào. Đổi chế độ thì chia lại đội.
func (h *Hub) SetRoom(s *Session, c RoomSet) error {
	if c.Mode != "" && !idPattern.MatchString(c.Mode) || c.Map != "" && !idPattern.MatchString(c.Map) ||
		c.Max != 0 && (c.Max < 1 || c.Max > maxRoomSize) || c.World != nil && (*c.World < 0 || *c.World > maxWorldMap) {
		return errBadRoom
	}
	c.Title = cleanText(c.Title, maxTitleRunes)
	h.mu.Lock()
	defer h.mu.Unlock()
	r := s.Room
	switch {
	case r == nil:
		return errNotInRoom
	case r.Host != s.ID:
		return errNotHost
	case r.Playing:
		return errPlaying
	case c.Max != 0 && c.Max < len(r.Members):
		return errTooSmall
	}
	changed := false
	if c.Title != "" && c.Title != r.Title {
		r.Title, changed = c.Title, true
	}
	if c.Map != "" && c.Map != r.Map {
		r.Map, changed = c.Map, true
	}
	if c.Max != 0 && c.Max != r.Max {
		r.Max, changed = c.Max, true
	}
	if c.World != nil && *c.World != r.World {
		r.World, changed = *c.World, true
	}
	if c.Mode != "" && c.Mode != r.Mode {
		r.Mode, changed = c.Mode, true
		for i, m := range r.Members {
			r.teams[m.ID] = i
		}
	}
	if changed {
		h.broadcastRoomLocked(r)
	}
	return nil
}

// RoomChat: chat trong phòng, chỉ người cùng phòng nhận (kể cả người gửi). Chung mức 1 tin/giây với chat sảnh.
func (h *Hub) RoomChat(s *Session, text string, now time.Time) error {
	text = cleanText(text, maxChatRunes)
	if text == "" {
		return errEmptyChat
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	r := s.Room
	if r == nil {
		return errNotInRoom
	}
	if now.Sub(s.lastChat) < chatInterval {
		return errChatFast
	}
	s.lastChat = now
	h.broadcastLocked(r.Members, map[string]any{"t": "room_chat", "from": s.ID, "name": s.Name, "text": text})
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
	delete(r.ready, s.ID)
	delete(r.teams, s.ID)
	for i, m := range r.Members {
		if m == s {
			r.Members = append(r.Members[:i:i], r.Members[i+1:]...)
			break
		}
	}
	if r.match != nil {
		r.match.drop(s.ID)
	}
	if slot, ok := r.slots[s.ID]; ok && r.netMatch && h.engine != nil { // rời giữa trận: bỏ cuộc (matchd loại người đó)
		h.engine.Send(map[string]any{"t": "leave", "mid": r.mid, "slot": slot})
		delete(r.slots, s.ID)
	}
	if len(r.Members) == 0 {
		delete(h.rooms, r.Code)
		if r.netMatch && h.engine != nil {
			h.engine.Send(map[string]any{"t": "close", "mid": r.mid})
		}
		r.Playing = false
		r.netMatch = false
		r.match = nil
		return
	}
	if r.Host == s.ID {
		r.Host = r.Members[0].ID
		delete(r.ready, r.Host) // thành chủ phòng: không còn trạng thái sẵn sàng
	}
	h.broadcastRoomLocked(r)
}

// StartMatch: host bắt đầu trận. Trận chạy trên server; client chỉ gửi hướng đi (Input).
func (h *Hub) StartMatch(s *Session) error { return h.StartMatchOn(s, "") }

// StartMatchOn: như StartMatch; pick là bản đồ chủ phòng vừa bốc, chỉ dùng khi phòng đang để bản đồ ngẫu nhiên.
func (h *Hub) StartMatchOn(s *Session, pick string) error {
	if pick != "" && !idPattern.MatchString(pick) {
		return errBadInput
	}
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
	if h.engine != nil { // có matchd: trận theo đúng luật game
		mapID := r.Map
		if mapID == randomMap && pick != "" {
			mapID = pick
		}
		return h.startNetMatchLocked(r, mapID)
	}
	if h.needEngine {
		return errNoEngine
	}
	r.match = newMatch(r.Members)
	r.Playing = true
	r.ready = nil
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

// round4: vị trí sảnh (bản đồ 150×150 ô: 0,0001 ≈ 0,6 px), đủ mịn để đi lại không giật.
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

const (
	maxLookKeys = 16
	maxLookLen  = 40
)

func lookToken(s string) bool {
	if s == "" || len(s) > maxLookLen {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

// SetLook lưu ngoại hình (chỉ để hiển thị, không ảnh hưởng luật chơi). Khóa/giá trị lạ bị bỏ qua.
func (h *Hub) SetLook(s *Session, look map[string]string) {
	clean := make(map[string]string, len(look))
	for k, v := range look {
		if len(clean) >= maxLookKeys {
			break
		}
		if lookToken(k) && lookToken(v) {
			clean[k] = v
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if maps.Equal(s.Look, clean) {
		return
	}
	s.Look = clean
	h.hallDirty = true
	if r := s.Room; r != nil { // đổi nhân vật / đồ trong phòng chờ: cả phòng thấy ngay
		h.broadcastLocked(r.Members, map[string]any{"t": "room", "room": h.roomStateLocked(r)})
	}
}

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
