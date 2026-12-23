package main

import (
	"context"
	"testing"
	"time"
)

func setOnline(t *testing.T, s *server, id int64, now time.Time, sec int) {
	t.Helper()
	if _, err := s.db.Exec(context.Background(), `INSERT INTO event_daily(account_id, day, online_sec) VALUES ($1,$2::text::date,$3)
		ON CONFLICT (account_id, day) DO UPDATE SET online_sec=$3`, id, eventDay(now), sec); err != nil {
		t.Fatal(err)
	}
}

func games(t *testing.T, s *server, id int64, name string) map[string]any {
	t.Helper()
	code, info := eventCall(t, s, id, "info", nil)
	if code != 200 {
		t.Fatalf("info %d %v", code, info)
	}
	return info["games"].(map[string]any)[name].(map[string]any)
}

func want(t *testing.T, s *server, id int64, path string, body map[string]any, code string) map[string]any {
	t.Helper()
	st, out := eventCall(t, s, id, path, body)
	got, _ := out["code"].(string)
	if (code == "") != (st == 200) || got != code {
		t.Fatalf("%s %v: muốn %q, được %d %v", path, body, code, st, out)
	}
	return out
}

func TestEventCare(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{})
	now := time.Date(2026, 3, 2, 3, 0, 0, 0, time.UTC)
	set := setClock(t, now)
	none := map[string]any{}
	want(t, s, a.ID, "care/feed", none, "event_early")
	for d := 0; d < 8; d++ {
		setOnline(t, s, a.ID, now, 1250) // 2 cơm
		want(t, s, a.ID, "care/feed", none, "")
		want(t, s, a.ID, "care/feed", none, "")
		want(t, s, a.ID, "care/feed", none, "event_early")
		setOnline(t, s, a.ID, now, 80000) // tối đa 11
		for i := 0; i < 9; i++ {
			want(t, s, a.ID, "care/feed", none, "")
		}
		want(t, s, a.ID, "care/feed", none, "event_claimed")
		if has := loadProf(t, s, a.ID).hasOwned("pet_Pet059"); has != (d == 7) {
			t.Fatalf("ngày %d: thú cưng = %v", d+1, has)
		}
		now = now.Add(24 * time.Hour)
		set(now)
	}
	if c := games(t, s, a.ID, "care"); c["cards"].(float64) != 0 || c["fed"].(float64) != 0 {
		t.Fatalf("đủ 8 thẻ thì gom lại từ đầu: %v", c)
	}
}

func TestEventPlant(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{"coins": 0})
	now := time.Date(2026, 3, 2, 3, 0, 0, 0, time.UTC)
	set := setClock(t, now)
	n, st := map[string]any{"tree": "normal"}, map[string]any{"tree": "star"}
	want(t, s, a.ID, "plant/harvest", n, "event_no_tree")
	want(t, s, a.ID, "plant/plant", map[string]any{"tree": "x"}, "bad_request")
	setOnline(t, s, a.ID, now, 5000)
	want(t, s, a.ID, "plant/plant", n, "") // online trước khi trồng không tính
	want(t, s, a.ID, "plant/plant", n, "event_planted")
	want(t, s, a.ID, "plant/harvest", n, "event_early")
	setOnline(t, s, a.ID, now, 5000+2450)
	want(t, s, a.ID, "plant/harvest", n, "")
	if q := loadProf(t, s, a.ID).stock("shield"); q != 2 {
		t.Fatalf("2 quả chín = 2 khiên, được %d", q)
	}
	want(t, s, a.ID, "plant/harvest", n, "event_early")
	setOnline(t, s, a.ID, now, 40000)
	if out := want(t, s, a.ID, "plant/harvest", n, ""); len(out["reward"].([]any)) != 4 {
		t.Fatalf("3 quả còn lại + quả sao: %v", out["reward"])
	}
	want(t, s, a.ID, "plant/harvest", n, "event_claimed")
	want(t, s, a.ID, "plant/plant", st, "event_no_seed")
	setStock(t, s, a.ID, starSeed, 1)
	want(t, s, a.ID, "plant/plant", st, "")
	if q := loadProf(t, s, a.ID).stock(starSeed); q != 0 {
		t.Fatal("phải trừ 1 hạt giống")
	}
	setOnline(t, s, a.ID, now, 41000)
	now = now.Add(24 * time.Hour) // 0h: cây + quả chín chưa hái biến mất
	set(now)
	want(t, s, a.ID, "plant/harvest", st, "event_no_tree")
	if _, ok := shopCatalog.goods("stock", starSeed); ok {
		t.Fatal("hạt giống không được bán ở Chợ / giao dịch")
	}
}

func TestEventMarble(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	a := newAcc(t, s, map[string]any{"coins": 0})
	now := time.Date(2026, 3, 2, 3, 0, 0, 0, time.UTC)
	set := setClock(t, now)
	none := map[string]any{}
	for i := 0; i < 3; i++ { // hỏi lại nhiều lần chỉ tặng 3 xúc xắc một lần
		if d := games(t, s, a.ID, "marble")["dice"].(float64); d != 3 {
			t.Fatalf("3 xúc xắc/ngày, được %v", d)
		}
	}
	for i := 0; i < 7; i++ {
		if err := s.eventMatch(ctx, "mb-"+string(rune('a'+i)), "normal", 90, []eventPlayer{{ID: a.ID}}, now); err != nil {
			t.Fatal(err)
		}
	}
	if d := games(t, s, a.ID, "marble")["dice"].(float64); d != 5 {
		t.Fatalf("7 trận = +2 xúc xắc: %v", d)
	}
	now = now.Add(48 * time.Hour)
	set(now)
	if d := games(t, s, a.ID, "marble")["dice"].(float64); d != 8 {
		t.Fatalf("xúc xắc để dành qua ngày: %v", d)
	}
	pos, faces := 0.0, map[float64]bool{}
	setDice := func(q string) {
		if _, err := s.db.Exec(ctx, `UPDATE event_state SET data = data || $2::text::jsonb WHERE account_id=$1 AND event='marble'`, a.ID, q); err != nil {
			t.Fatal(err)
		}
	}
	setDice(`{"dice":99}`)
	cells := float64(len(eventCfg.Marble.Cells))
	for i := 0; i < 60; i++ {
		before := games(t, s, a.ID, "marble")
		out := want(t, s, a.ID, "marble/roll", none, "")
		ex := out["extra"].(map[string]any)
		r := ex["roll"].(float64)
		faces[r] = true
		to := pos + r
		lap := 0.0
		if to > cells {
			to, lap = to-cells, 1
		}
		after := out["info"].(map[string]any)["games"].(map[string]any)["marble"].(map[string]any)
		if ex["from"].(float64) != pos || ex["to"].(float64) != to || after["pos"].(float64) != to || after["laps"].(float64) != before["laps"].(float64)+lap || len(out["reward"].([]any)) != 1 {
			t.Fatalf("lăn %v từ %v: %v %v", r, pos, ex, after)
		}
		pos = to
		if after["laps"].(float64) >= 10 {
			break
		}
	}
	if len(faces) != 6 {
		t.Fatalf("thiếu mặt xúc xắc: %v", faces)
	}
	setDice(`{"laps":10,"dice":5}`)
	want(t, s, a.ID, "marble/roll", none, "event_laps")
	setDice(`{"laps":0,"dice":0}`)
	want(t, s, a.ID, "marble/roll", none, "event_no_dice")
	// hòm thưởng 10 / 30 / 60
	setDice(`{"chests":31,"slots":[]}`)
	want(t, s, a.ID, "marble/slot", map[string]any{"slot": 2}, "event_early")
	want(t, s, a.ID, "marble/slot", map[string]any{"slot": 1}, "")
	want(t, s, a.ID, "marble/slot", map[string]any{"slot": 1}, "event_claimed")
	want(t, s, a.ID, "marble/slot", map[string]any{"slot": 9}, "bad_request")
	want(t, s, a.ID, "marble/slot", map[string]any{"slot": 0}, "")
	setDice(`{"chests":64}`)
	want(t, s, a.ID, "marble/slot", map[string]any{"slot": 2}, "")
	if m := games(t, s, a.ID, "marble"); m["chests"].(float64) != 4 {
		t.Fatalf("mở hết 3 hòm: trừ 60, còn 4: %v", m)
	}
	want(t, s, a.ID, "marble/slot", map[string]any{"slot": 0}, "event_early")
}

func TestEventFruit(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{"stock": map[string]any{"dart": 5}})
	now := time.Date(2026, 3, 4, 3, 0, 0, 0, time.UTC) // thứ Tư, tuần từ 02/03
	set := setClock(t, now)
	if eventWeek(now) != "2026-03-02" || eventWeek(now.Add(4*24*time.Hour)) != "2026-03-02" || eventWeek(now.Add(5*24*time.Hour)) != "2026-03-09" {
		t.Fatal("tuần tính từ thứ Hai")
	}
	f := map[string]any{"slot": 0}
	want(t, s, a.ID, "fruit/claim", f, "event_early")
	for i, d := range []string{"2026-03-01", "2026-03-02", "2026-03-04"} { // Chủ nhật tuần trước không tính
		s.db.Exec(context.Background(), `INSERT INTO event_daily(account_id, day, matches) VALUES ($1,$2::text::date,$3)`, a.ID, d, []int{30, 2, 2}[i])
	}
	want(t, s, a.ID, "fruit/claim", f, "event_early")
	s.db.Exec(context.Background(), `UPDATE event_daily SET matches=3 WHERE account_id=$1 AND day='2026-03-04'`, a.ID)
	want(t, s, a.ID, "fruit/claim", f, "")
	if p := loadProf(t, s, a.ID); p.stock("dart") != 0 || p.stock("needle") != 10 {
		t.Fatalf("nộp 5 phi tiêu nhận 10 kim: %v", p.stockMap())
	}
	want(t, s, a.ID, "fruit/claim", f, "event_claimed")
	s.db.Exec(context.Background(), `UPDATE event_daily SET matches=20 WHERE account_id=$1 AND day='2026-03-04'`, a.ID)
	want(t, s, a.ID, "fruit/claim", map[string]any{"slot": 3}, "not_owned")
	set(now.Add(7 * 24 * time.Hour))
	want(t, s, a.ID, "fruit/claim", f, "event_early")
}

// Ước lượng 💧 phát ra mỗi ngày (chưa kể giá trị vật phẩm): người chơi 2 giờ, 10 trận.
func TestEventCoinBudget(t *testing.T) {
	avg := func(p []eventGift) float64 {
		n := 0.0
		for _, g := range p {
			n += float64(g.Coins)
		}
		return n / float64(len(p))
	}
	c := &eventCfg.gamesConf
	care := 11*avg(c.Care.Pool) + avg(c.Care.Full)
	plant := avg(c.Plant["normal"].Star)
	cell, chest, dice := 0.0, 0.0, 0.0
	for _, x := range c.Marble.Cells {
		if len(x.Pool) > 0 {
			cell += avg(x.Pool)
		}
		chest += float64(x.Chest)
		dice += float64(x.Dice)
	}
	k := float64(len(c.Marble.Cells))
	rolls := 6.0 / (1 - dice/k)
	slots := 0.0
	for _, s := range c.Marble.Slots {
		for _, g := range s.Rw {
			slots += float64(g.Coins)
		}
	}
	marble := rolls * (cell/k + chest/k*slots/60)
	daily := 0.0
	for _, d := range eventCfg.Daily.Cells {
		for _, g := range d {
			daily += float64(g.Coins)
		}
	}
	daily /= 20
	today := 0.0
	for _, q := range eventCfg.Quest.Today {
		for _, g := range q.Rw {
			today += float64(g.Coins)
		}
	}
	sum := care + plant + marble + daily + today
	t.Logf("💧/ngày: điểm danh %.0f, nhiệm vụ ngày %.0f, mèo %.0f, cây %.0f, đảo %.0f (%.1f lượt) = %.0f", daily, today, care, plant, marble, rolls, sum)
	if sum > 1800 {
		t.Fatalf("phát quá nhiều 💧: %.0f/ngày", sum)
	}
}
