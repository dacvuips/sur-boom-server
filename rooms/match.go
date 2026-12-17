package main

// Trận giai đoạn 1: khung đồng bộ server-authoritative. Mỗi người có vị trí (ô lưới, số thực) và hướng đi;
// server bước mô phỏng ở nhịp cố định, client chỉ nhận trạng thái. Chưa có bom, vật phẩm, va chạm tường —
// các phần đó thêm vào đây sau, cùng giao thức (lệnh vào, trạng thái ra).

import "sort"

const (
	matchW     = 15
	matchH     = 15
	matchSpeed = 4.0 // ô/giây
)

var spawns = [4][2]float64{{1, 1}, {matchW - 2, 1}, {1, matchH - 2}, {matchW - 2, matchH - 2}}

type matchPlayer struct {
	ID     int64
	X, Y   float64
	DX, DY int
	Alive  bool
}

type match struct {
	tick    int
	players map[int64]*matchPlayer
}

func newMatch(members []*Session) *match {
	m := &match{players: map[int64]*matchPlayer{}}
	for i, s := range members {
		sp := spawns[i%len(spawns)]
		m.players[s.ID] = &matchPlayer{ID: s.ID, X: sp[0], Y: sp[1], Alive: true}
	}
	return m
}

func (m *match) setDir(id int64, dx, dy int) {
	if p := m.players[id]; p != nil && p.Alive {
		p.DX, p.DY = dx, dy
	}
}

// drop: người rời phòng giữa trận thì không còn trong mô phỏng.
func (m *match) drop(id int64) {
	delete(m.players, id)
}

// step: bước dt giây. Vị trí bị giữ trong bàn chơi.
func (m *match) step(dt float64) {
	m.tick++
	for _, p := range m.players {
		if !p.Alive {
			continue
		}
		p.X = clampRange(p.X+float64(p.DX)*matchSpeed*dt, 0, matchW-1)
		p.Y = clampRange(p.Y+float64(p.DY)*matchSpeed*dt, 0, matchH-1)
	}
}

// snapshot: trạng thái gửi cho người chơi, thứ tự theo id để so sánh ổn định.
func (m *match) snapshot() map[string]any {
	ids := make([]int64, 0, len(m.players))
	for id := range m.players {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	list := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		p := m.players[id]
		list = append(list, map[string]any{"id": p.ID, "x": round2(p.X), "y": round2(p.Y), "alive": p.Alive})
	}
	return map[string]any{"t": "match", "tick": m.tick, "players": list}
}

func clampRange(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
