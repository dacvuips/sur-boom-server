package main

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"
)

func TestEventEgg(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{"coins": 0})
	mon := time.Date(2026, 3, 2, 3, 0, 0, 0, time.UTC)
	set := setClock(t, mon)
	slot := func(i int) map[string]any { return map[string]any{"slot": i % 5} }
	hammers := func() int64 { return loadProf(t, s, a.ID).stock(eggHammer) }
	want(t, s, a.ID, "egg/smash", slot(0), "event_no_hammer")
	want(t, s, a.ID, "egg/smash", map[string]any{"slot": 5}, "bad_request")
	setStock(t, s, a.ID, eggHammer, 40)
	want(t, s, a.ID, "egg/smash", slot(0), "")
	want(t, s, a.ID, "egg/smash", slot(0), "event_claimed") // đập lại quả đã vỡ: không mất búa
	if hammers() != 39 {
		t.Fatalf("ngày thường 1 búa / quả, còn %d", hammers())
	}
	for i := 1; i < 20; i++ {
		if games(t, s, a.ID, "egg")["is_gold"].(bool) {
			t.Fatalf("chưa đủ 20 quả đã có trứng vàng (%d)", i)
		}
		want(t, s, a.ID, "egg/smash", slot(i), "")
	}
	left := hammers()
	if left != 20 {
		t.Fatalf("20 quả = 20 búa, còn %d", left)
	}
	for i := 0; i < 5; i++ {
		if !games(t, s, a.ID, "egg")["is_gold"].(bool) {
			t.Fatal("đủ 20 quả phải có 5 trứng vàng")
		}
		if out := want(t, s, a.ID, "egg/smash", slot(i), ""); !out["extra"].(map[string]any)["gold"].(bool) {
			t.Fatal("phải là trứng vàng")
		}
	}
	if e := games(t, s, a.ID, "egg"); hammers() != left || e["is_gold"].(bool) || e["hits"].(float64) != 0 {
		t.Fatalf("trứng vàng miễn phí, xong thì đếm lại: %v", e)
	}
	set(mon.Add(6 * 24 * time.Hour)) // Chủ nhật: 1 búa 2 quả
	for i := 0; i < 5; i++ {
		want(t, s, a.ID, "egg/smash", slot(i), "")
	}
	if hammers() != left-3 {
		t.Fatalf("5 quả ngày x2 = 3 búa, dùng %d", left-hammers())
	}
	set(mon.Add(7 * 24 * time.Hour)) // nửa búa còn lại vẫn dùng được
	want(t, s, a.ID, "egg/smash", slot(0), "")
	want(t, s, a.ID, "egg/smash", slot(1), "")
	if hammers() != left-4 {
		t.Fatalf("dùng %d búa", left-hammers())
	}
	if _, ok := shopCatalog.goods("stock", eggHammer); ok || !serverStock[eggHammer] {
		t.Fatal("búa không được bán ở Chợ và chỉ server đổi số lượng")
	}
}

func TestEventCard(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	a := newAcc(t, s, map[string]any{"coins": 0})
	now := time.Date(2026, 3, 2, 3, 0, 0, 0, time.UTC)
	set := setClock(t, now)
	old := eventCfg.Card.Chance
	defer func() { eventCfg.Card.Chance = old }()
	n := 0
	play := func(win bool) {
		n++
		if err := s.eventMatch(ctx, fmt.Sprintf("card-%d", n), "normal", 90, []eventPlayer{{ID: a.ID, Win: win}}, now); err != nil {
			t.Fatal(err)
		}
	}
	wait := func() float64 { return games(t, s, a.ID, "card")["wait"].(float64) }
	want(t, s, a.ID, "card/flip", map[string]any{"slot": 0}, "event_no_card")
	eventCfg.Card.Chance = 0
	play(true)
	eventCfg.Card.Chance = 100
	play(false)
	if wait() != 0 {
		t.Fatal("thua hoặc không trúng thì không có thẻ")
	}
	for i := 0; i < 5; i++ {
		play(true)
	}
	if wait() != 3 {
		t.Fatalf("giữ tối đa 3 lượt: %v", wait())
	}
	if c := games(t, s, a.ID, "card"); len(c) != 4 { // wait, chance, max_day, table
		t.Fatalf("không được lộ nội dung thẻ trước khi lật: %v", c)
	}
	want(t, s, a.ID, "card/flip", map[string]any{"slot": 3}, "bad_request")
	for i := 0; i < 3; i++ {
		out := want(t, s, a.ID, "card/flip", map[string]any{"slot": i}, "")
		if ex := out["extra"].(map[string]any); len(ex["cards"].([]any)) != 3 || ex["slot"].(float64) != float64(i) || len(out["reward"].([]any)) != 1 {
			t.Fatalf("lật thẻ: %v", out)
		}
	}
	want(t, s, a.ID, "card/flip", map[string]any{"slot": 0}, "event_no_card")
	for i := 0; i < 5; i++ {
		play(true)
	}
	if wait() != 2 {
		t.Fatalf("tối đa 5 lượt/ngày: %v", wait())
	}
	now = now.Add(24 * time.Hour)
	set(now)
	play(true)
	if wait() != 3 {
		t.Fatalf("sang ngày mới được tiếp: %v", wait())
	}
}

// Bốc 100.000 lần: tỉ lệ thật phải khớp bảng (nút Tỉ lệ hiện đúng bảng này).
func TestEventRollOdds(t *testing.T) {
	const n = 100000
	for name, table := range map[string][]eventRoll{"egg": eventCfg.Egg.Table, "gold": eventCfg.Egg.Gold, "card": eventCfg.Card.Table} {
		got := map[eventGift]int{}
		for i := 0; i < n; i++ {
			g, err := roll(table)
			if err != nil {
				t.Fatal(err)
			}
			got[g]++
		}
		for _, r := range table {
			p := float64(r.W) / float64(rollTotal(table))
			if d := math.Abs(float64(got[r.eventGift])/n - p); d > 6*math.Sqrt(p*(1-p)/n) {
				t.Errorf("%s %+v: bảng %.4f, thật %.4f", name, r.eventGift, p, float64(got[r.eventGift])/n)
			}
		}
	}
}

// Giá trị nhận về so với giá búa: khoảng 70-85% (tính vật phẩm theo giá Siêu Thị, gồm cả trứng vàng);
// riêng 💧 luôn dưới giá búa kể cả ngày 1 búa đập 2 quả — không in được 💧.
func TestEventEggBudget(t *testing.T) {
	wear := 0.0
	for _, it := range eventCfg.wear {
		wear += float64(it.Price) / float64(len(eventCfg.wear))
	}
	ev := func(table []eventRoll) (all, coins float64) {
		for _, r := range table {
			w := float64(r.W) / float64(rollTotal(table))
			coins += w * float64(r.Coins)
			all += w * float64(r.Coins)
			if r.Item != "" {
				all += w * float64(r.N*shopCatalog.byStock[r.Item].Price)
			}
			if r.Wear > 0 {
				all += w * wear
				coins += w * float64(eventCfg.Wear.Coins) // xấu nhất: đã có đủ đồ, đổi ra 💧
			}
		}
		return
	}
	a, c := ev(eventCfg.Egg.Table)
	ga, gc := ev(eventCfg.Egg.Gold)
	k := float64(eggBatch) / float64(eventCfg.Egg.GoldEvery)
	price := float64(shopCatalog.byStock[eggHammer].Price)
	all, coins := (a+k*ga)/price, (c+k*gc)/price
	ca, _ := ev(eventCfg.Card.Table)
	t.Logf("trứng: nhận về %.0f%% giá búa, riêng 💧 %.0f%% (ngày x2: %.0f%%); trứng vàng ~%.0f 💧/quả; thẻ ~%.0f 💧/lượt", all*100, coins*100, coins*200, ga, ca)
	if all < 0.7 || all > 0.85 || coins*2 >= 1 {
		t.Fatal("lệch cân bằng")
	}
}
