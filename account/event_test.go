package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Event (event.go) với Postgres thật — cần TEST_DATABASE_URL trỏ vào database RIÊNG (bom_test).

func eventCall(t *testing.T, s *server, id int64, path string, body any) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	s.routeEvent(mux)
	method, b := "GET", []byte(nil)
	if body != nil {
		method = "POST"
		b, _ = json.Marshal(body)
	}
	if path[0] != '/' { // "/v1/…": đường dẫn đủ (couple.go)
		path = "/v1/event/" + path
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+accessTok(t, s, id))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func setClock(t *testing.T, at time.Time) func(time.Time) {
	eventNow = func() time.Time { return at }
	t.Cleanup(func() { eventNow = time.Now })
	return func(n time.Time) { at = n }
}

func stayOnline(t *testing.T, s *server, id int64, from time.Time, mins int) time.Time {
	t.Helper()
	for i := 0; i <= mins; i++ {
		if err := s.eventOnline(context.Background(), []int64{id}, from.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	return from.Add(time.Duration(mins) * time.Minute)
}

func onlineSec(t *testing.T, s *server, id int64) float64 {
	t.Helper()
	code, info := eventCall(t, s, id, "info", nil)
	if code != 200 {
		t.Fatalf("info: %d %v", code, info)
	}
	return info["online"].(float64)
}

func TestEventDay(t *testing.T) {
	if d := eventDay(time.Date(2026, 1, 1, 16, 59, 59, 0, time.UTC)); d != "2026-01-01" {
		t.Fatal(d)
	}
	if d := eventDay(time.Date(2026, 1, 1, 17, 0, 0, 0, time.UTC)); d != "2026-01-02" {
		t.Fatal("ngày mới lúc 0h giờ Việt Nam: ", d)
	}
}

func TestEventsConfig(t *testing.T) {
	if len(eventCfg.Daily.Cells) != 20 || len(eventCfg.Quest.Chains) != 3 {
		t.Fatal("events.json sai số ô / chuỗi")
	}
	for _, ch := range eventCfg.Quest.Chains {
		if len(ch.Steps) != 10 {
			t.Fatalf("%s: %d bậc", ch.ID, len(ch.Steps))
		}
		for _, st := range ch.Steps {
			if st.Mode != "" && !chainHas(ch.ID, st.Mode) {
				t.Fatalf("%s: chế độ %s không thuộc chuỗi", ch.ID, st.Mode)
			}
		}
	}
	bad := bytes.Replace(eventsJSON, []byte(`"needle"`), []byte(`"khong_co"`), 1)
	if _, err := parseEvents(bad); err == nil {
		t.Fatal("mã vật phẩm sai phải bị chặn lúc khởi động")
	}
}

func TestEventOnline(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	a := newAcc(t, s, map[string]any{})
	t0 := time.Date(2026, 3, 2, 3, 0, 0, 0, time.UTC)
	setClock(t, t0)
	end := stayOnline(t, s, a.ID, t0, 10)
	if n := onlineSec(t, s, a.ID); n != 600 {
		t.Fatalf("10 phút = 600 giây, được %v", n)
	}
	for i := 0; i < 20; i++ { // gọi dồn / gọi lùi giờ không cộng thêm
		s.eventOnline(ctx, []int64{a.ID, a.ID + 999}, end)
		s.eventOnline(ctx, []int64{a.ID}, end.Add(-time.Minute))
	}
	if n := onlineSec(t, s, a.ID); n != 600 {
		t.Fatalf("gọi lặp vẫn 600, được %v", n)
	}
	s.eventOnline(ctx, []int64{a.ID}, end.Add(3*time.Hour)) // nghỉ 3 giờ: không cộng khoảng trống
	if n := onlineSec(t, s, a.ID); n != 600 {
		t.Fatalf("khoảng trống không tính, được %v", n)
	}
	s.eventOnline(ctx, []int64{a.ID}, end.Add(3*time.Hour+2*time.Minute)) // báo trễ: tối đa 75 giây
	if n := onlineSec(t, s, a.ID); n != 675 {
		t.Fatalf("báo trễ cộng tối đa 75, được %v", n)
	}
}

func TestEventDailyClaim(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{"coins": 0})
	day := time.Date(2026, 3, 2, 3, 0, 0, 0, time.UTC) // thứ Hai
	set := setClock(t, day)
	if code, out := eventCall(t, s, a.ID, "daily/claim", map[string]any{}); code != 409 || out["code"] != "event_early" {
		t.Fatalf("chưa đủ phút: %d %v", code, out)
	}
	set(stayOnline(t, s, a.ID, day, 20))
	// bấm 8 lần cùng lúc: chỉ một lần được
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, _ := eventCall(t, s, a.ID, "daily/claim", map[string]any{}); code == 200 {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if c := loadProf(t, s, a.ID).num("coins"); ok != 1 || c != 200 {
		t.Fatalf("nhận đúng 1 lần 200 💧: ok=%d coins=%d", ok, c)
	}
	if n := ledgerCount(t, s, a.ID, "event_daily"); n != 1 {
		t.Fatalf("sổ ghi %d dòng", n)
	}
	// đi hết 20 ô (có ngày nghỉ, có Chủ nhật x2), hôm sau vòng mới
	for i := 2; i <= 21; i++ {
		day = day.Add(24 * time.Hour)
		if i == 4 {
			day = day.Add(24 * time.Hour) // nghỉ một ngày: không mất tiến độ
		}
		set(stayOnline(t, s, a.ID, day, 20))
		before := loadProf(t, s, a.ID)
		code, out := eventCall(t, s, a.ID, "daily/claim", map[string]any{})
		if code != 200 {
			t.Fatalf("ô %d: %d %v", i, code, out)
		}
		n := out["info"].(map[string]any)["daily"].(map[string]any)["n"].(float64)
		if want := float64((i-1)%20 + 1); n != want {
			t.Fatalf("lần %d: ô %v, muốn %v", i, n, want)
		}
		after := loadProf(t, s, a.ID)
		if i == 6 { // 08/03/2026 là Chủ nhật: thuốc x2 -> x4
			if after.stock("potion")-before.stock("potion") != 4 {
				t.Fatalf("Chủ nhật x2: %v", out["reward"])
			}
		}
		if i == 20 && len(after.owned()) != len(before.owned())+1 {
			t.Fatalf("ô 20 phải có 1 món đồ mặc: %v", out["reward"])
		}
	}
	_, info := eventCall(t, s, a.ID, "info", nil)
	if b := info["boost"].(map[string]any); b["exp"].(float64) <= 0 || b["coins"].(float64) <= 0 {
		t.Fatalf("thẻ tăng 50%%: %v", b)
	}
}

func TestEventQuest(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	a, b := newAcc(t, s, map[string]any{"coins": 0}), newAcc(t, s, map[string]any{"coins": 0})
	now := time.Date(2026, 3, 2, 3, 0, 0, 0, time.UTC)
	set := setClock(t, now)
	match := func(mid, mode string, sec int64, ps ...eventPlayer) {
		t.Helper()
		if err := s.eventMatch(ctx, mid, mode, sec, ps, now); err != nil {
			t.Fatal(err)
		}
	}
	chain := func(id int64, name string) (step, n float64) {
		t.Helper()
		_, info := eventCall(t, s, id, "info", nil)
		for _, c := range info["quest"].(map[string]any)["chains"].([]any) {
			if m := c.(map[string]any); m["id"] == name {
				return m["step"].(float64), m["n"].(float64)
			}
		}
		t.Fatal("không có chuỗi " + name)
		return
	}
	match("m-1", "normal", 30, eventPlayer{ID: a.ID, Win: true}) // quá ngắn
	if _, n := chain(a.ID, "classic"); n != 0 {
		t.Fatal("trận dưới 60 giây không tính")
	}
	for i := 0; i < 3; i++ { // cùng mã trận: một lần
		match("m-2", "normal", 90, eventPlayer{ID: a.ID, Win: true, Kills: 4}, eventPlayer{ID: b.ID}, eventPlayer{ID: 987654})
	}
	_, info := eventCall(t, s, a.ID, "info", nil)
	if m := info["quest"].(map[string]any)["matches"].(float64); m != 1 {
		t.Fatalf("trùng mã trận: %v trận", m)
	}
	if _, n := chain(a.ID, "world"); n != 0 {
		t.Fatal("trận thường không tính cho Đại Chiến")
	}
	if code, out := eventCall(t, s, a.ID, "quest/claim", map[string]any{"chain": "classic"}); code != 200 || loadProf(t, s, a.ID).num("coins") != 150 {
		t.Fatalf("nhận bậc 1: %d %v", code, out)
	}
	// bậc 2 (thắng 1) đếm từ lúc mở bậc: trận thắng trước đó không tính
	if st, n := chain(a.ID, "classic"); st != 1 || n != 0 {
		t.Fatalf("bậc 2 phải bắt đầu từ 0: %v %v", st, n)
	}
	if code, out := eventCall(t, s, a.ID, "quest/claim", map[string]any{"chain": "classic"}); code != 409 || out["code"] != "event_early" {
		t.Fatalf("chưa xong bậc 2: %d %v", code, out)
	}
	match("m-3", "w:paint", 600, eventPlayer{ID: a.ID, Kills: 9}) // bậc 1 của Đại Chiến cần Đấu Trường
	if _, n := chain(a.ID, "world"); n != 0 {
		t.Fatal("sai chế độ thì không tính")
	}
	match("m-4", "w:arena", 300, eventPlayer{ID: a.ID})
	match("m-5", "w:boss", 300, eventPlayer{ID: a.ID, Win: true})
	if _, n := chain(a.ID, "world"); n != 1 {
		t.Fatal("Đấu Trường phải tính")
	}
	if _, n := chain(a.ID, "boss"); n != 1 {
		t.Fatal("Chiến dịch Boss tính cho chuỗi quái vật")
	}
	// nhiệm vụ ngày: 4 trận, 13 hạ gục
	for i, want := range []int{200, 409} {
		if code, out := eventCall(t, s, a.ID, "quest/claim", map[string]any{"today": "kill"}); code != want {
			t.Fatalf("nhiệm vụ ngày lần %d: %d %v", i, code, out)
		}
	}
	if code, _ := eventCall(t, s, b.ID, "quest/claim", map[string]any{"today": "kill"}); code != 409 {
		t.Fatal("người chưa đủ không nhận được")
	}
	if code, _ := eventCall(t, s, a.ID, "quest/claim", map[string]any{"today": "x"}); code != 400 {
		t.Fatal("mã sai")
	}
	// qua ngày: nhiệm vụ ngày làm lại, chuỗi giữ nguyên
	now = now.Add(24 * time.Hour)
	set(now)
	if code, _ := eventCall(t, s, a.ID, "quest/claim", map[string]any{"today": "kill"}); code != 409 {
		t.Fatal("ngày mới phải đếm lại từ 0")
	}
	if st, _ := chain(a.ID, "classic"); st != 1 {
		t.Fatal("chuỗi không mất khi qua ngày")
	}
	// tối đa 30 trận tính mỗi ngày
	for i := 0; i < 35; i++ {
		match("d-"+time.Duration(i).String(), "boss_hunt", 90, eventPlayer{ID: a.ID, Kills: 1})
	}
	_, info = eventCall(t, s, a.ID, "info", nil)
	if m := info["quest"].(map[string]any)["matches"].(float64); m != 30 {
		t.Fatalf("tối đa 30 trận/ngày, được %v", m)
	}
}

func TestEventInternalNeedsSecret(t *testing.T) {
	s := testServer()
	s.cfg.InternalSecret = "bi-mat"
	mux := http.NewServeMux()
	s.routeEvent(mux)
	for _, p := range []string{"online", "match"} {
		r := httptest.NewRequest("POST", "/internal/event/"+p, bytes.NewReader([]byte(`{}`)))
		r.Header.Set("X-Internal-Secret", "sai")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s: %d", p, w.Code)
		}
	}
}

func TestAddExp(t *testing.T) {
	p := &gameProfile{data: map[string]any{"exp": 50.0, "level": 1.0}}
	p.addExp(300) // 350: lên cấp 2 (-100), cấp 3 (-200), còn 50
	if p.num("level") != 3 || p.num("exp") != 50 {
		t.Fatalf("cấp %d exp %d", p.num("level"), p.num("exp"))
	}
}
