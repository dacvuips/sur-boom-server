package main

// Bản đồ lớn chơi chung (500×500, tối đa 100 người / bản đồ, ~10 máy lấp chỗ). Trọng tài là "worldd":
// Godot không giao diện chạy chính WorldManager / WorldSim / các chế độ của game (scripts/net/world_server.gd).
// worldd nối vào /worldd (cổng nội bộ, không qua Caddy), xác thực bằng MATCHD_SECRET như matchd.
//
//   client -> rooms : {"t":"world_join","mode","map","bar","bag","role"}  {"t":"world_input","inp"}  {"t":"world_leave"}
//   rooms -> client : {"t":"wstate","s"} (trạng thái theo vùng nhìn, chỉ chuyển tiếp)
//                     {"t":"world_go","mode","map"} (chủ phòng vào bản đồ lớn: cả phòng vào theo, chung một đội)
//                     {"t":"world_end","reason"} (worldd mất kết nối)
//   rooms -> worldd : {"t":"join","uid","name","look","mode","map","party","bar","bag","role"}
//                     {"t":"input","uid","inp"}  {"t":"leave","uid"}
//   worldd -> rooms : {"t":"hello","secret"}  {"t":"wstate","uid","s"}  {"t":"wfail","uid","code"}
//
// Phòng (≤ 4 người) = một đội: rooms gắn party = mã phòng; worldd xếp người cùng party vào chung đội, chung bản đồ.

import (
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const worlddMaxMessage = 4 << 20 // tin từ worldd: trạng thái đầy đủ lúc vào bản đồ (lưới 500×500 nén) có thể lớn

var (
	errNoWorld    codeErr = "no_world" // chưa có worldd: client tự chơi bản đồ trong máy
	errBadMode    codeErr = "bad_mode"
	errNotInWorld codeErr = "not_in_world"
)

// chế độ bản đồ lớn (WorldManager.MODES)
var worldModes = map[string]bool{"arena": true, "survival": true, "zombie": true, "time_bomb": true, "paint": true,
	"super": true, "vip": true, "hero": true, "boss": true}

var worldRoles = map[string]bool{"": true, "warrior": true, "mage": true}

type worldMember struct {
	sess *Session
	mode string
}

// WorldRelay: chuyển tin giữa người chơi và worldd. Không giữ trạng thái trận, chỉ biết ai đang ở bản đồ nào.
type WorldRelay struct {
	hub     *Hub
	mu      sync.Mutex
	link    EngineLink
	members map[int64]*worldMember
}

func NewWorldRelay(h *Hub) *WorldRelay {
	return &WorldRelay{hub: h, members: map[int64]*worldMember{}}
}

// SetLink gắn / gỡ (nil) worldd. Mất worldd: mọi người đang ở bản đồ lớn nhận world_end.
func (w *WorldRelay) SetLink(e EngineLink) {
	w.mu.Lock()
	old := w.members
	w.link = e
	if e == nil {
		w.members = map[int64]*worldMember{}
	}
	w.mu.Unlock()
	if e == nil {
		for _, m := range old {
			w.hub.sendIfLive(m.sess, map[string]any{"t": "world_end", "reason": "engine_lost"})
		}
	}
}

func (w *WorldRelay) send(v any) error {
	if w.link == nil {
		return errNoWorld
	}
	if err := w.link.Send(v); err != nil {
		return errNoWorld
	}
	return nil
}

type worldJoinMsg struct {
	Mode string         `json:"mode"`
	Map  string         `json:"map"` // như mọi tin khác (inMsg.Map): luôn là chuỗi trên dây, dù map bản đồ lớn là số 0..2
	Bar  []string       `json:"bar"`
	Bag  map[string]int `json:"bag"`
	Role string         `json:"role"`
	Inp  map[string]any `json:"inp"`
}

// Dispatch: tin world_* của người chơi. handled = false nếu không phải tin của bản đồ lớn.
func (w *WorldRelay) Dispatch(s *Session, typ string, raw []byte) (bool, error) {
	switch typ {
	case "world_join", "world_input", "world_leave":
	default:
		return false, nil
	}
	var m worldJoinMsg
	if err := json.Unmarshal(raw, &m); err != nil {
		return true, errBadInput
	}
	switch typ {
	case "world_join":
		return true, w.Join(s, m)
	case "world_input":
		return true, w.Input(s, m.Inp)
	default:
		w.Leave(s)
		return true, nil
	}
}

// Join: vào bản đồ lớn của chế độ m.Mode. Đang ở phòng có người khác: party = mã phòng (chung đội);
// chủ phòng vào thì báo cả phòng vào theo (world_go), mỗi máy tự gửi world_join kèm túi đồ của mình.
func (w *WorldRelay) Join(s *Session, m worldJoinMsg) error {
	if !worldModes[m.Mode] {
		return errBadMode
	}
	mapN, _ := strconv.Atoi(m.Map)
	if mapN < 0 || mapN > 2 {
		mapN = 0
	}
	if !worldRoles[m.Role] {
		m.Role = ""
	}
	party, name, look, others := "", "", map[string]string{}, []*Session(nil)
	w.hub.mu.Lock()
	name = s.Name
	for k, v := range s.Look {
		look[k] = v
	}
	if r := s.Room; r != nil && len(r.Members) > 1 {
		party = r.Code
		if r.Host == s.ID {
			for _, o := range r.Members {
				if o != s {
					others = append(others, o)
				}
			}
		}
	}
	w.hub.mu.Unlock()

	w.mu.Lock()
	defer w.mu.Unlock()
	err := w.send(map[string]any{"t": "join", "uid": s.ID, "name": name, "look": look, "mode": m.Mode, "map": mapN,
		"party": party, "bar": cleanBar(m.Bar), "bag": cleanBag(m.Bag), "role": m.Role})
	if err != nil {
		return err
	}
	w.members[s.ID] = &worldMember{sess: s, mode: m.Mode}
	for _, o := range others {
		if cur := w.members[o.ID]; cur != nil && cur.sess == o {
			continue // đã ở bản đồ lớn
		}
		w.hub.sendIfLive(o, map[string]any{"t": "world_go", "mode": m.Mode, "map": mapN})
	}
	return nil
}

// Input: lệnh của người chơi -> worldd (đã lọc).
func (w *WorldRelay) Input(s *Session, in map[string]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if cur := w.members[s.ID]; cur == nil || cur.sess != s {
		return errNotInWorld
	}
	return w.send(map[string]any{"t": "input", "uid": s.ID, "inp": cleanWorldInput(in)})
}

// Leave: rời bản đồ lớn (bấm thoát hoặc ngắt kết nối). Phiên cũ bị máy khác thay thì không đụng phiên mới.
func (w *WorldRelay) Leave(s *Session) {
	w.mu.Lock()
	defer w.mu.Unlock()
	cur := w.members[s.ID]
	if cur == nil || cur.sess != s {
		return
	}
	delete(w.members, s.ID)
	w.send(map[string]any{"t": "leave", "uid": s.ID})
}

// State: trạng thái từ worldd cho một người -> chuyển nguyên văn.
func (w *WorldRelay) State(uid int64, state string) {
	w.mu.Lock()
	cur := w.members[uid]
	w.mu.Unlock()
	if cur == nil {
		return // đã rời: worldd sẽ nhận leave
	}
	if !w.hub.sendIfLive(cur.sess, map[string]any{"t": "wstate", "s": state}) {
		w.Leave(cur.sess)
	}
}

// Fail: worldd không xếp được người vào (bản đồ đầy, chế độ sai).
func (w *WorldRelay) Fail(uid int64, code string) {
	w.mu.Lock()
	cur := w.members[uid]
	delete(w.members, uid)
	w.mu.Unlock()
	if cur != nil {
		w.hub.sendIfLive(cur.sess, map[string]any{"t": "error", "op": "world_join", "code": cleanText(code, 32)})
	}
}

// sendIfLive: gửi nếu phiên còn là phiên đang online của tài khoản.
func (h *Hub) sendIfLive(s *Session, v any) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.ID] != s {
		return false
	}
	h.sendLocked(s, v)
	return true
}

// cleanWorldInput: hướng (dir, dir2), cờ một lần (bomb, ctrl, remote), kỹ năng 1..3, ô túi 0..8,
// view [cột, hàng] (tâm camera khi đang xem người khác, để worldd gửi đúng vùng nhìn). Còn lại bỏ.
func cleanWorldInput(in map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		switch k {
		case "dir", "dir2":
			if s, ok := v.(string); ok && inputDirs[s] {
				out[k] = s
			}
		case "bomb", "ctrl", "remote":
			if b, ok := v.(bool); ok && b {
				out[k] = true
			}
		case "skill":
			if f, ok := v.(float64); ok && f >= 1 && f <= 3 && f == float64(int(f)) {
				out[k] = int(f)
			}
		case "bag":
			if f, ok := v.(float64); ok && f >= 0 && f <= 8 && f == float64(int(f)) {
				out[k] = int(f)
			}
		case "view":
			if a, ok := v.([]any); ok && len(a) == 2 {
				c, ok1 := a[0].(float64)
				r, ok2 := a[1].(float64)
				if ok1 && ok2 && c >= 0 && r >= 0 && c < 500 && r < 500 {
					out[k] = []int{int(c), int(r)}
				}
			}
		}
	}
	return out
}

// thanh vật phẩm: tối đa 12 mã món (chữ thường, số, _)
func cleanBar(in []string) []string {
	out := []string{}
	for _, s := range in {
		if len(out) >= 12 {
			break
		}
		if s == "" || lookToken(s) {
			out = append(out, s)
		}
	}
	return out
}

// túi đồ mang vào: tối đa 64 loại, mỗi loại 0..999
func cleanBag(in map[string]int) map[string]int {
	out := map[string]int{}
	for k, v := range in {
		if len(out) >= 64 {
			break
		}
		if lookToken(k) && v > 0 {
			if v > 999 {
				v = 999
			}
			out[k] = v
		}
	}
	return out
}

// serveWorldd: cổng nội bộ cho worldd. Tin đầu phải là hello đúng MATCHD_SECRET.
func (s *server) serveWorldd(w http.ResponseWriter, r *http.Request) {
	if s.matchdSecret == "" || s.world == nil {
		http.Error(w, "worldd tắt", http.StatusNotFound)
		return
	}
	conn, err := wsUpgrade(w, r)
	if err != nil {
		return
	}
	conn.limit = worlddMaxMessage
	defer conn.close()
	conn.setReadDeadline(time.Now().Add(authTimeout))
	first, err := conn.readMessage()
	if err != nil {
		return
	}
	var hello struct {
		T      string `json:"t"`
		Secret string `json:"secret"`
	}
	if json.Unmarshal(first, &hello) != nil || hello.T != "hello" ||
		subtle.ConstantTimeCompare([]byte(hello.Secret), []byte(s.matchdSecret)) != 1 {
		writeErr(conn, "hello", "unauthorized")
		return
	}
	link := &matchdConn{conn: conn}
	s.world.SetLink(link)
	log.Printf("worldd: đã nối (%s)", r.RemoteAddr)
	defer func() {
		s.world.mu.Lock()
		same := s.world.link == EngineLink(link)
		s.world.mu.Unlock()
		if same {
			s.world.SetLink(nil)
			log.Printf("worldd: mất kết nối")
		}
	}()
	link.Send(map[string]any{"t": "welcome"})
	for {
		conn.setReadDeadline(time.Now().Add(idleTimeout))
		msg, err := conn.readMessage()
		if err != nil {
			return
		}
		s.world.fromEngine(msg)
	}
}

func (w *WorldRelay) fromEngine(msg []byte) {
	var m struct {
		T    string          `json:"t"`
		UID  json.RawMessage `json:"uid"`
		S    string          `json:"s"`
		Code string          `json:"code"`
	}
	if json.Unmarshal(msg, &m) != nil {
		return
	}
	uid, err := strconv.ParseInt(string(m.UID), 10, 64)
	if err != nil && m.T != "ping" {
		return
	}
	switch m.T {
	case "wstate":
		w.State(uid, m.S)
	case "wfail":
		w.Fail(uid, m.Code)
	}
}
