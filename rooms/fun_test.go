package main

import (
	"testing"
	"time"
)

// Lịch khớp với game (tools/test_fun.gd): 4 ngày đi hết 8 chế độ, đổi lúc 0h Việt Nam.
func TestFunSchedule(t *testing.T) {
	if d := funOnDay(20000); d[0] != "snow" || d[1] != "rabbit" {
		t.Fatalf("ngày 20000: %v", d)
	}
	seen := map[string]bool{}
	for d := int64(20000); d < 20004; d++ {
		for _, m := range funOnDay(d) {
			seen[m] = true
		}
	}
	if len(seen) != len(funList) {
		t.Fatalf("4 ngày phải đủ 8 chế độ: %v", seen)
	}
	if funDay(time.Unix(1766509199, 0))+1 != funDay(time.Unix(1766509200, 0)) {
		t.Fatal("phải đổi ngày lúc 0h Việt Nam")
	}
	mid := time.Unix(1766509200, 0)
	old, now := funOnDay(funDay(mid) - 1)[0], funOnDay(funDay(mid))[0]
	if !funOpen(old, mid.Add(time.Minute)) || funOpen(old, mid.Add(3*time.Minute)) {
		t.Fatal("chế độ hôm qua chỉ được nới 2 phút")
	}
	if !funOpen(now, mid.Add(12*time.Hour)) {
		t.Fatal("chế độ hôm nay phải mở")
	}
}

func TestFunJoin(t *testing.T) {
	h := NewHub(1)
	w := NewWorldRelay(h)
	w.SetLink(&fakeEngine{})
	a := NewSession(1, "A")
	h.Connect(a)
	today := funOnDay(funDay(time.Now()))
	if err := w.Join(a, worldJoinMsg{Mode: today[0]}); err != nil {
		t.Fatalf("chế độ hôm nay: %v", err)
	}
	other := funOnDay(funDay(time.Now()) + 2)[0]
	funAll = false
	if err := w.Join(a, worldJoinMsg{Mode: other}); err != errNotToday {
		t.Fatalf("chế độ chưa tới ngày phải bị chặn: %v", err)
	}
	funAll = true
	defer func() { funAll = false }()
	if err := w.Join(a, worldJoinMsg{Mode: other}); err != nil {
		t.Fatalf("FUN_ALL phải mở hết: %v", err)
	}
}
