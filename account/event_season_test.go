package main

import (
	"testing"
	"time"
)

func TestSeasonDates(t *testing.T) {
	at := func(y int, m time.Month, d, h int) string { // giờ Việt Nam
		_, k := eventCfg.seasonsConf.at(time.Date(y, m, d, h, 0, 0, 0, vnZone).UTC())
		return k
	}
	for want, got := range map[string]string{
		"xmas-2026": at(2026, 12, 18, 0) + at(2026, 12, 17, 23), // 0h ngày 18 mở, 23h ngày 17 chưa
		"xmas-2027": at(2028, 1, 3, 23) + at(2028, 1, 4, 0),     // qua năm mới vẫn là mùa 2027
	} {
		if got != want {
			t.Errorf("muốn %s, được %s", want, got)
		}
	}
	bad := seasonsConf{Seasons: []seasonConf{{ID: "x", From: "13-01", To: "01-03", NeedSec: 1, Cells: [][]eventGift{{{Coins: 1}}}}}}
	if bad.check(func(string, []eventGift) error { return nil }) == nil {
		t.Error("ngày sai phải bị chặn lúc khởi động")
	}
}

func TestEventSeason(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{"coins": 0})
	day := func(d int) time.Time { return time.Date(2026, 12, d, 3, 0, 0, 0, time.UTC) }
	set := setClock(t, day(10))
	season := func() map[string]any {
		_, info := eventCall(t, s, a.ID, "info", nil)
		m, _ := info["season"].(map[string]any)
		return m
	}
	coins := func() int64 { return loadProf(t, s, a.ID).num("coins") }
	if season() != nil {
		t.Fatal("chưa tới mùa")
	}
	setOnline(t, s, a.ID, day(10), 9999)
	want(t, s, a.ID, "season/claim", map[string]any{}, "event_off")

	set(day(22))
	want(t, s, a.ID, "season/claim", map[string]any{}, "event_early")
	setOnline(t, s, a.ID, day(22), 300)
	want(t, s, a.ID, "season/claim", map[string]any{}, "")
	want(t, s, a.ID, "season/claim", map[string]any{}, "event_claimed")
	if m := season(); m["n"].(float64) != 1 || m["done"] != true || m["x2"] != false || coins() != 300 {
		t.Fatalf("ô 1: %v, 💧 %d", m, coins())
	}
	set(day(24)) // nghỉ ngày 23 không mất ô; 24 là ngày lễ: x2
	setOnline(t, s, a.ID, day(24), 300)
	want(t, s, a.ID, "season/claim", map[string]any{}, "")
	if n := loadProf(t, s, a.ID).stock(eggHammer); n != 2 {
		t.Fatalf("ngày lễ quà x2, được %d búa", n)
	}
	for d := 26; d <= 30; d++ {
		set(day(d))
		setOnline(t, s, a.ID, day(d), 300)
		want(t, s, a.ID, "season/claim", map[string]any{}, "")
	}
	if m := season(); m["n"].(float64) != 7 || coins() != 1300 {
		t.Fatalf("đủ 7 ô: %v, 💧 %d", m, coins())
	}
	set(day(31)) // hết quà
	setOnline(t, s, a.ID, day(31), 300)
	want(t, s, a.ID, "season/claim", map[string]any{}, "event_claimed")
	next := day(20).AddDate(1, 0, 0) // năm sau bắt đầu lại; món đã có thì đổi ra 💧 (grant)
	set(next)
	if m := season(); m["n"].(float64) != 0 {
		t.Fatalf("mùa mới phải từ ô 1: %v", m)
	}
}
