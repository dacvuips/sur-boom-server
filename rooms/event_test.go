package main

import "testing"

func TestMatchEvent(t *testing.T) {
	a, b, c := &Session{ID: 11}, &Session{ID: 22}, &Session{ID: 33}
	r := &Room{Mode: "normal", Members: []*Session{a, b, c}, slots: map[int64]int{11: 0, 22: 1, 44: 2}}
	e := matchEvent(r, "M-1@x", []int{1}, [][]int{{0, 2, 30, 1}, {1, 5, 40, 0}, {2, 9, 9, 9}, {7}}, 95)
	if e.Mode != "normal" || e.Sec != 95 || len(e.Players) != 2 { // c vào sau (không có chỗ), 44 đã rời phòng
		t.Fatalf("%+v", e)
	}
	if e.Players[0] != (eventPlayer{ID: 11, Kills: 2, Boxes: 30, Rescues: 1}) || e.Players[1] != (eventPlayer{ID: 22, Win: true, Kills: 5, Boxes: 40}) {
		t.Fatalf("%+v", e.Players)
	}
	// matchd bản cũ không gửi stats: vẫn tính trận, số liệu 0
	if e := matchEvent(r, "M", nil, nil, 95); len(e.Players) != 2 || e.Players[0].Kills != 0 {
		t.Fatalf("%+v", e)
	}
}

func TestWorldRoundEvent(t *testing.T) {
	h := NewHub(1)
	w := NewWorldRelay(h)
	w.members[5] = &worldMember{sess: &Session{ID: 5}, mode: "paint"}
	got := make(chan eventMatch, 1)
	w.event = func(e eventMatch) { got <- e }
	w.fromEngine([]byte(`{"t":"wround","mid":"paint-1","mode":"paint","sec":600,"players":[{"uid":5,"win":true,"kills":3,"boxes":8,"rescues":1},{"uid":6,"win":true}]}`))
	e := <-got
	if e.Mode != "w:paint" || e.Mid != "w-paint-1@"+runNonce || len(e.Players) != 1 || e.Players[0] != (eventPlayer{ID: 5, Win: true, Kills: 3, Boxes: 8, Rescues: 1}) {
		t.Fatalf("%+v", e)
	}
	w.fromEngine([]byte(`{"t":"wround","mid":"x","mode":"khong_co","sec":600,"players":[{"uid":5}]}`))
	if len(got) != 0 {
		t.Fatal("chế độ lạ phải bỏ")
	}
}
