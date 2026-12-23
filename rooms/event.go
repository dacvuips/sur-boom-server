package main

// Event ở server phòng: chỉ báo SỐ LIỆU cho server tài khoản (account/event.go), không giữ tiến độ.
//
//	mỗi 60 giây    -> POST /internal/event/online {ids}          ai đang online (điểm danh cần 20 phút)
//	trận matchd xong -> POST /internal/event/match               matchd gửi thêm stats:[[chỗ, hạ, hộp, cứu]] + sec trong tin "over"
//	vòng Đại Chiến  -> POST /internal/event/match                worldd gửi {"t":"wround", mid, mode, sec, players:[{uid, win, kills, boxes, rescues}]}
//
// Chế độ Đại Chiến mang tiền tố "w:" ("w:paint") để không lẫn với chế độ cùng tên của Truyền Thống.

import (
	"context"
	"log"
	"time"
)

const (
	onlineEvery = 60 * time.Second // account/event.go: pingMax phải lớn hơn khoảng này
	onlineChunk = 500
)

type eventPlayer struct {
	ID      int64 `json:"id"`
	Win     bool  `json:"win"`
	Kills   int   `json:"kills"`
	Boxes   int   `json:"boxes"`
	Rescues int   `json:"rescues"`
}

type eventMatch struct {
	Mid     string        `json:"mid"`
	Mode    string        `json:"mode"`
	Sec     int           `json:"sec"`
	Players []eventPlayer `json:"players"`
}

// matchEvent: số liệu từng người CÒN trong phòng khi trận xong (gọi khi đang giữ h.mu).
func matchEvent(r *Room, mid string, win []int, stats [][]int, sec int) eventMatch {
	won := map[int]bool{}
	for _, w := range win {
		won[w] = true
	}
	by := map[int][]int{}
	for _, st := range stats {
		if len(st) == 4 {
			by[st[0]] = st
		}
	}
	e := eventMatch{Mid: mid, Mode: r.Mode, Sec: sec}
	for _, m := range r.Members {
		slot, ok := r.slots[m.ID]
		if !ok {
			continue
		}
		p := eventPlayer{ID: m.ID, Win: won[slot]}
		if st := by[slot]; st != nil {
			p.Kills, p.Boxes, p.Rescues = st[1], st[2], st[3]
		}
		e.Players = append(e.Players, p)
	}
	return e
}

func (h *Hub) onlineIDs() []int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := make([]int64, 0, len(h.sessions))
	for id := range h.sessions {
		ids = append(ids, id)
	}
	return ids
}

func (g *accountGuild) eventPost(path string, body any) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := g.post(ctx, path, body, nil); err != nil {
		log.Printf("rooms: %s: %v", path, err)
	}
}

func (g *accountGuild) EventMatch(e eventMatch) { g.eventPost("/internal/event/match", e) }

// eventOnlineLoop chạy suốt đời server.
func (g *accountGuild) eventOnlineLoop(h *Hub) {
	for range time.Tick(onlineEvery) {
		ids := h.onlineIDs()
		for len(ids) > 0 {
			n := min(len(ids), onlineChunk)
			g.eventPost("/internal/event/online", map[string]any{"ids": ids[:n]})
			ids = ids[n:]
		}
	}
}
