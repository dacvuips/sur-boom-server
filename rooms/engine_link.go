package main

// Trận theo đúng luật game: chạy trong "matchd" — một tiến trình Godot không giao diện dùng chính engine.gd của game.
// matchd tự nối vào /matchd (cổng nội bộ, không qua Caddy) và xác thực bằng MATCHD_SECRET.
//
//   rooms -> matchd : {"t":"create","mid","cfg"}   {"t":"input","mid","slot","inp"}   {"t":"close","mid"}
//   matchd -> rooms : {"t":"hello","secret"}       {"t":"state","mid","s"}  (s = trạng thái engine, base64, chỉ chuyển tiếp)
//                     {"t":"over","mid","win":[chỗ thắng],"stats":[[chỗ,hạ,hộp,cứu]],"sec"}  (stats, sec: event.go; win: điểm hội, guild.go; matchd cũ không gửi)
//
// Người chơi gửi {"t":"minput","inp":{...}}; rooms lọc khóa/giá trị rồi chuyển cho matchd theo chỗ (slot) của người đó.

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const matchdMaxMessage = 1 << 20 // tin từ matchd (trạng thái trận) lớn hơn lệnh của người chơi

var errNoEngine codeErr = "no_engine" // chưa có matchd nối vào: chưa chơi chung được

// EngineLink: đường tới matchd. nil khi chưa nối.
type EngineLink interface {
	Send(v any) error
}

type matchdConn struct {
	conn *wsConn
	mu   sync.Mutex
}

func (m *matchdConn) Send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conn.writeText(b)
}

// lệnh hợp lệ của người chơi trong trận (giống input của engine.gd)
var inputDirs = map[string]bool{"": true, "up": true, "down": true, "left": true, "right": true}
var inputFlags = map[string]bool{"bomb": true, "ctrl": true, "alt": true, "skill": true, "item": true, "remote": true}

// cleanInput: chỉ giữ dir/dir2 (hướng), cờ một lần (bomb, ctrl, ...) và bag (ô túi 0..8). Còn lại bỏ.
func cleanInput(in map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		switch {
		case k == "dir" || k == "dir2":
			if s, ok := v.(string); ok && inputDirs[s] {
				out[k] = s
			}
		case inputFlags[k]:
			if b, ok := v.(bool); ok && b {
				out[k] = true
			}
		case k == "n": // số thứ tự lệnh: matchd báo lại để máy khách so đúng thời điểm
			if f, ok := v.(float64); ok && f >= 1 && f <= 1e9 && f == float64(int(f)) {
				out[k] = int(f)
			}
		case k == "bag":
			if f, ok := v.(float64); ok && f >= 0 && f <= 8 && f == float64(int(f)) {
				out[k] = int(f)
			}
		}
	}
	return out
}

// SetEngine gắn / gỡ (nil) matchd.
func (h *Hub) SetEngine(e EngineLink) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.engine = e
	if e == nil { // matchd mất: các trận đang chạy kết thúc
		for _, r := range h.rooms {
			if r.Playing && r.netMatch {
				r.Playing = false
				r.netMatch = false
				h.broadcastLocked(r.Members, map[string]any{"t": "match_end", "reason": "engine_lost"})
				h.broadcastRoomLocked(r)
			}
		}
		h.hallDirty = true
	}
}

// startNetMatchLocked: gửi cấu hình trận cho matchd (mapID: bản đồ của trận này, khác r.Map khi phòng để ngẫu nhiên). Chỗ (slot) theo thứ tự vào phòng.
func (h *Hub) startNetMatchLocked(r *Room, mapID string) error {
	if h.engine == nil {
		return errNoEngine
	}
	h.matchSeq++
	r.mid = r.Code + "-" + strconv.Itoa(h.matchSeq)
	r.slots = map[int64]int{}
	players := make([]map[string]any, 0, len(r.Members))
	for i, s := range r.Members {
		r.slots[s.ID] = i
		look := map[string]string{}
		for k, v := range s.Look {
			look[k] = v
		}
		players = append(players, map[string]any{"slot": i, "id": s.ID, "name": s.Name, "look": look, "team": r.teams[s.ID], "role": s.heroRole()})
	}
	cfg := map[string]any{"mode": r.Mode, "map_id": mapID, "max": r.Max, "players": players}
	if err := h.engine.Send(map[string]any{"t": "create", "mid": r.mid, "cfg": cfg}); err != nil {
		return errNoEngine
	}
	r.Playing = true
	r.netMatch = true
	r.ready = nil // đánh xong về phòng: bấm sẵn sàng lại
	for _, s := range r.Members {
		h.sendLocked(s, map[string]any{"t": "match_start", "room": r.Code, "mid": r.mid, "slot": r.slots[s.ID], "cfg": cfg})
	}
	h.broadcastRoomLocked(r)
	h.hallDirty = true
	return nil
}

// MatchInput: lệnh của người chơi -> matchd.
func (h *Hub) MatchInput(s *Session, in map[string]any) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := s.Room
	if r == nil || !r.Playing || !r.netMatch || h.engine == nil {
		return errNotInRoom
	}
	slot, ok := r.slots[s.ID]
	if !ok {
		return errNotInRoom
	}
	return h.engine.Send(map[string]any{"t": "input", "mid": r.mid, "slot": slot, "inp": cleanInput(in)})
}

func (h *Hub) roomByMidLocked(mid string) *Room {
	for _, r := range h.rooms {
		if r.mid == mid && r.netMatch {
			return r
		}
	}
	return nil
}

// EngineState: trạng thái trận từ matchd -> mọi người trong phòng (không giải mã, chỉ chuyển tiếp).
func (h *Hub) EngineState(mid, state string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.roomByMidLocked(mid)
	if r == nil {
		if h.engine != nil { // phòng đã giải tán: báo matchd dừng trận
			h.engine.Send(map[string]any{"t": "close", "mid": mid})
		}
		return
	}
	h.broadcastLocked(r.Members, map[string]any{"t": "mstate", "s": state})
}

// EngineOver: trận kết thúc -> phòng về trạng thái chờ.
func (h *Hub) EngineOver(mid string, win []int) { h.engineOver(mid, win, nil, 0) }

func (h *Hub) engineOver(mid string, win []int, stats [][]int, sec int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.roomByMidLocked(mid)
	if r == nil {
		return
	}
	if h.matchOver != nil {
		if pts := matchPoints(r, win); len(pts) > 0 {
			go h.matchOver(mid+"@"+runNonce, pts)
		}
	}
	if h.matchEvent != nil && sec > 0 {
		if e := matchEvent(r, mid+"@"+runNonce, win, stats, sec); len(e.Players) > 0 {
			go h.matchEvent(e)
		}
	}
	r.Playing = false
	r.netMatch = false
	h.broadcastLocked(r.Members, map[string]any{"t": "match_end", "reason": "over"})
	h.broadcastRoomLocked(r)
	h.hallDirty = true
}

// serveMatchd: cổng nội bộ cho matchd. Tin đầu phải là hello đúng MATCHD_SECRET.
func (s *server) serveMatchd(w http.ResponseWriter, r *http.Request) {
	if s.matchdSecret == "" {
		http.Error(w, "matchd tắt", http.StatusNotFound)
		return
	}
	conn, err := wsUpgrade(w, r)
	if err != nil {
		return
	}
	conn.limit = matchdMaxMessage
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
	s.hub.SetEngine(link)
	log.Printf("matchd: đã nối (%s)", r.RemoteAddr)
	defer func() {
		s.hub.mu.Lock()
		same := s.hub.engine == EngineLink(link)
		s.hub.mu.Unlock()
		if same {
			s.hub.SetEngine(nil)
			log.Printf("matchd: mất kết nối")
		}
	}()
	link.Send(map[string]any{"t": "welcome"})
	for {
		conn.setReadDeadline(time.Now().Add(idleTimeout))
		msg, err := conn.readMessage()
		if err != nil {
			if !errors.Is(err, errProtocol) {
				return
			}
			return
		}
		var m struct {
			T     string  `json:"t"`
			Mid   string  `json:"mid"`
			S     string  `json:"s"`
			Win   []int   `json:"win"`
			Stats [][]int `json:"stats"` // event.go: [chỗ, hạ, hộp, cứu]
			Sec   int     `json:"sec"`
		}
		if json.Unmarshal(msg, &m) != nil {
			continue
		}
		switch m.T {
		case "state":
			s.hub.EngineState(m.Mid, m.S)
		case "over":
			s.hub.engineOver(m.Mid, m.Win, m.Stats, m.Sec)
		}
	}
}
