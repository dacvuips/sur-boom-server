package main

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestFishMonth(t *testing.T) {
	at := time.Date(2026, 12, 31, 17, 0, 0, 0, time.UTC) // 0h ngày 1/1/2027 ở Việt Nam
	if fishMonth(at) != "2027-01" || lastMonth(at) != "2026-12" || lastMonth(time.Date(2027, 3, 31, 5, 0, 0, 0, time.UTC)) != "2027-02" {
		t.Fatal(fishMonth(at), lastMonth(at))
	}
}

func TestFishing(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{"coins": 0})
	now := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	set := setClock(t, now)
	want(t, s, a.ID, "fish/pull", map[string]any{}, "fish_gone") // chưa thả câu
	cast := func() time.Duration {
		t.Helper()
		_, r := eventCall(t, s, a.ID, "fish/cast", map[string]any{})
		x := r["extra"].(map[string]any)
		b := int64(x["bite"].(float64))
		if w := eventCfg.Fish.Wait; b < w[0] || b >= w[1] {
			t.Fatalf("giờ cắn %d", b)
		}
		return time.Duration(b) * time.Millisecond
	}
	bite := cast()
	set(now.Add(bite - time.Millisecond))
	want(t, s, a.ID, "fish/pull", map[string]any{}, "fish_gone") // giật sớm
	set(now.Add(bite + 3*time.Second))
	want(t, s, a.ID, "fish/pull", map[string]any{}, "fish_gone") // giật muộn
	set(now)
	pts, coins, best := int64(0), int64(0), int64(0)
	n := int(eventCfg.Fish.Casts) - 1
	for i := 0; i < n; i++ {
		set(now)
		bite = cast()
		set(now.Add(bite + 300*time.Millisecond))
		_, r := eventCall(t, s, a.ID, "fish/pull", map[string]any{})
		x := r["extra"].(map[string]any)
		var k fishKind
		for _, y := range eventCfg.Fish.Kinds {
			if y.ID == x["kind"] {
				k = y
			}
		}
		cm := int64(x["cm"].(float64))
		if k.ID == "" || cm < k.Min || cm > k.Max {
			t.Fatalf("cá sai: %v", x)
		}
		pts, coins, best = pts+k.Pts, coins+k.Coins.Coins, max(best, cm)
		if i == 0 {
			want(t, s, a.ID, "fish/pull", map[string]any{}, "fish_gone") // một lần thả một con
		}
	}
	want(t, s, a.ID, "fish/cast", map[string]any{}, "fish_done")
	_, info := eventCall(t, s, a.ID, "info", nil)
	f := info["fish"].(map[string]any)
	if int64(f["pts"].(float64)) != pts || f["left"].(float64) != 0 || f["rank"].(float64) != 1 || f["prize"] != nil {
		t.Fatalf("trạng thái câu cá: %v, muốn %d điểm", f, pts)
	}
	if got := loadProf(t, s, a.ID).num("coins"); got != coins {
		t.Fatalf("💧 %d, muốn %d", got, coins)
	}
	set(now.Add(24 * time.Hour))
	cast() // hôm sau có lượt mới

	// xếp hạng + quà tháng: bằng điểm thì ai đạt trước đứng trên; sang tháng nhận đúng một lần
	b, c := newAcc(t, s, map[string]any{"coins": 0}), newAcc(t, s, map[string]any{"coins": 0})
	ctx := context.Background()
	for i, x := range []struct{ id, pts int64 }{{a.ID, 50}, {b.ID, 50}, {c.ID, 10}} {
		if _, err := s.db.Exec(ctx, `INSERT INTO fish_month(month, account_id, points, updated_at) VALUES ('2026-12',$1,$2,$3)
			ON CONFLICT (month, account_id) DO UPDATE SET points=$2, updated_at=$3`, x.id, x.pts, now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.inTx(ctx, func(tx pgx.Tx) error {
		for i, id := range []int64{a.ID, b.ID, c.ID} {
			if r, _, err := fishRank(ctx, tx, id, "2026-12"); err != nil || r != int64(i+1) {
				return fmt.Errorf("hạng %d, muốn %d (%v)", r, i+1, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want(t, s, b.ID, "fish/prize", map[string]any{}, "event_claimed") // chưa hết tháng
	set(time.Date(2027, 1, 1, 3, 0, 0, 0, time.UTC))
	want(t, s, b.ID, "fish/prize", map[string]any{}, "")
	want(t, s, b.ID, "fish/prize", map[string]any{}, "event_claimed")
	if n := loadProf(t, s, b.ID).num("coins"); n != 2000 {
		t.Fatalf("hạng 2 được %d", n)
	}
	want(t, s, c.ID, "fish/prize", map[string]any{}, "event_claimed") // chưa đủ điểm tối thiểu
	_, info = eventCall(t, s, b.ID, "info", nil)
	if f := info["fish"].(map[string]any); f["pts"].(float64) != 0 || f["rank"].(float64) != 0 {
		t.Fatalf("tháng mới phải về 0: %v", f)
	}
}

func TestCouple(t *testing.T) {
	s := testDB(t)
	ring := map[string]any{"coins": 0, "stock": map[string]any{"ring_heart": 1}}
	a, b, c := newAcc(t, s, ring), newAcc(t, s, ring), newAcc(t, s, ring)
	set := setClock(t, time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)) // 23h Việt Nam
	call := func(id int64, path string, body map[string]any, code string) {
		t.Helper()
		want(t, s, id, "/v1/couple/"+path, body, code)
	}
	rings := func(id int64) int64 { return loadProf(t, s, id).stock("ring_heart") }
	to := func(id int64) map[string]any { return map[string]any{"id": id, "ring": "ring_heart"} }
	call(a.ID, "propose", to(b.ID), "couple_friend")
	ctx := context.Background()
	if err := s.inTx(ctx, func(tx pgx.Tx) error {
		if err := makeFriends(ctx, tx, a.ID, b.ID); err != nil {
			return err
		}
		return makeFriends(ctx, tx, c.ID, b.ID)
	}); err != nil {
		t.Fatal(err)
	}
	call(a.ID, "propose", map[string]any{"id": b.ID, "ring": "revive"}, "bad_request")
	call(a.ID, "propose", map[string]any{"id": b.ID, "ring": "ring_rose"}, "couple_ring")
	call(a.ID, "propose", map[string]any{"id": a.ID, "ring": "ring_heart"}, "bad_request")
	call(a.ID, "propose", to(b.ID), "")
	call(a.ID, "propose", to(b.ID), "couple_wait")
	if rings(a.ID) != 0 {
		t.Fatal("nhẫn phải rời túi lúc ngỏ lời")
	}
	// từ chối -> người gửi lấy lại nhẫn đúng một lần
	call(c.ID, "answer", map[string]any{"id": a.ID, "ok": true}, "couple_none") // không phải lời ngỏ cho mình
	call(b.ID, "answer", map[string]any{"id": a.ID, "ok": false}, "")
	call(b.ID, "answer", map[string]any{"id": a.ID, "ok": true}, "couple_none")
	call(a.ID, "cancel", map[string]any{}, "")
	call(a.ID, "cancel", map[string]any{}, "couple_none")
	if rings(a.ID) != 1 {
		t.Fatalf("nhẫn trả lại: %d", rings(a.ID))
	}
	// a và c cùng ngỏ lời với b, b cũng ngỏ lời với a; b nhận a -> nhẫn của c và của b về lại
	call(a.ID, "propose", to(b.ID), "")
	call(c.ID, "propose", to(b.ID), "")
	call(b.ID, "propose", to(a.ID), "")
	var wg sync.WaitGroup
	for _, x := range [][2]int64{{b.ID, a.ID}, {b.ID, c.ID}, {a.ID, b.ID}} { // ba lời nhận cùng lúc
		wg.Add(1)
		go func() {
			defer wg.Done()
			eventCall(t, s, x[0], "/v1/couple/answer", map[string]any{"id": x[1], "ok": true})
		}()
	}
	wg.Wait()
	var n int64
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM couples c JOIN couples d ON d.account_id=c.partner_id AND d.partner_id=c.account_id`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("phải có đúng một cặp, có %d dòng khớp (%v)", n, err)
	}
	for _, id := range []int64{a.ID, b.ID, c.ID} {
		eventCall(t, s, id, "/v1/couple/cancel", map[string]any{}) // ai bị trả nhẫn thì lấy về
	}
	if got := rings(a.ID) + rings(b.ID) + rings(c.ID); got != 2 {
		t.Fatalf("3 nhẫn, 1 cái đã trao: còn phải là 2, có %d", got)
	}
	var x, y int64
	if err := s.db.QueryRow(ctx, `SELECT account_id, partner_id FROM couples LIMIT 1`).Scan(&x, &y); err != nil {
		t.Fatal(err)
	}
	other := a.ID + b.ID + c.ID - x - y
	if other != b.ID && rings(other) == 1 {
		call(other, "propose", to(b.ID), "couple_taken")
	}
	// kỷ niệm: ngày nhận lời là ngày 1
	call(x, "prize", map[string]any{"slot": 100}, "event_early")
	set(time.Date(2027, 3, 28, 16, 59, 0, 0, time.UTC)) // ngày thứ 99
	call(x, "prize", map[string]any{"slot": 100}, "event_early")
	set(time.Date(2027, 3, 28, 17, 1, 0, 0, time.UTC)) // qua 0h: ngày thứ 100
	call(x, "prize", map[string]any{"slot": 100}, "")
	call(x, "prize", map[string]any{"slot": 100}, "event_claimed")
	call(x, "prize", map[string]any{"slot": 99}, "bad_request")
	if v := loadProf(t, s, x).num("coins"); v != 1000 {
		t.Fatalf("quà 100 ngày: %d", v)
	}
	call(y, "break", map[string]any{}, "")
	call(x, "break", map[string]any{}, "couple_none")
	call(x, "prize", map[string]any{"slot": 200}, "couple_none")
}
