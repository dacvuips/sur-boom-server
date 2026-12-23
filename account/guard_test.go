package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

// guardAfter: kiểm hồ sơ của người lưu lần trước cách đây elapsed.
func guardAfter(old, sent map[string]any, elapsed time.Duration, gm bool) (map[string]any, []violation) {
	now := time.Now()
	return guardProfile(old, sent, newGuardBank(now.Add(-elapsed)), now, gm)
}

// Lưu dồn dập không in được tiền: 1.000 lần lưu liền nhau chỉ được đúng một phần base.
func TestGuardSpam(t *testing.T) {
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	bank := newGuardBank(now)
	p := map[string]any{"coins": 500.0, "stock": map[string]any{}}
	push := func() {
		sent := map[string]any{"coins": 1e8, "xu": 1e8, "exp": 1e8, "stock": map[string]any{"needle": 99.0, "dart": 99.0}}
		out, _ := guardProfile(p, sent, bank, now, false)
		b, _ := json.Marshal(out)
		p = map[string]any{}
		json.Unmarshal(b, &p)
	}
	for i := 0; i < 1000; i++ {
		push()
	}
	st := p["stock"].(map[string]any)
	if p["coins"] != 2500.0 || p["xu"] != 300.0 || p["exp"] != 2000.0 || st["needle"] != 0.0 || st["dart"] != 6.0 {
		t.Fatalf("lưu dồn dập in được: %v", p)
	}
	// Cả ngày lưu mỗi phút: không quá hạn mức ngày (đầu ngày đầy + 24 giờ tích lại).
	for i := 0; i < 24*60; i++ {
		now = now.Add(time.Minute)
		push()
	}
	r := counterRules
	if c := p["coins"].(float64) - 500; c > 2*r["coins"].day || c < r["coins"].day {
		t.Fatalf("💧 một ngày: %v", c)
	}
	if x := p["xu"].(float64); x > 2*r["xu"].day {
		t.Fatalf("Xu một ngày: %v", x)
	}
}

// Người chơi thật: nghỉ 1 giờ rồi lưu, hay lưu sau mỗi trận, đều không bị cắt; chơi xong nghỉ thì hạn mức đầy lại.
func TestGuardHonest(t *testing.T) {
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	bank := newGuardBank(now)
	coins, xu, dart := 500.0, 0.0, 0.0
	for i := 0; i < 100; i++ { // 5 giờ, 3 phút một trận, thắng đậm (240 + 20 lần hạ) và nhặt xu
		now = now.Add(3 * time.Minute)
		old := map[string]any{"coins": coins, "xu": xu, "stock": map[string]any{"dart": dart}}
		coins, xu, dart = coins+500, xu+250, dart+2
		_, vs := guardProfile(old, map[string]any{"coins": coins, "xu": xu, "stock": map[string]any{"dart": dart}}, bank, now, false)
		if len(vs) != 0 {
			t.Fatalf("trận %d bị cắt oan: %v", i, vs)
		}
	}
	bank.tick(now.Add(25 * time.Hour))
	if len(bank.Left) != 0 {
		t.Fatalf("nghỉ một ngày mà hạn mức chưa đầy: %v", bank.Left)
	}
}

// Khối ô mở rộng: phải trả đúng giá, không quên khối cũ, không mở khối lạ.
func TestGuardBlocks(t *testing.T) {
	old := map[string]any{"coins": 2100.0, "ext_blocks": []any{0.0}}
	// trả đủ tiền
	out, vs := guardAfter(old, map[string]any{"coins": 100.0, "ext_blocks": []any{0.0, 2.0}}, 0, false)
	if len(vs) != 0 || len(out["ext_blocks"].([]any)) != 2 || out["coins"] != int64(100) {
		t.Fatalf("mua khối hợp lệ bị chặn: %v %v", vs, out)
	}
	// không trừ tiền: tính vào hạn mức; hết hạn mức thì bị trừ
	bank := newGuardBank(time.Now())
	bank.spend("coins", 2000)
	out, vs = guardProfile(old, map[string]any{"coins": 2100.0, "ext_blocks": []any{0.0, 1.0}}, bank, time.Now(), false)
	if len(vs) != 1 || out["coins"].(int64) > 101 {
		t.Fatalf("mở khối không trả tiền: %v %v", vs, out)
	}
	// khối lạ, trùng, không đủ tiền; máy gửi thiếu thì giữ khối cũ
	bank = newGuardBank(time.Now())
	bank.spend("coins", 2000)
	out, _ = guardProfile(map[string]any{"coins": 10.0, "ext_blocks": []any{0.0}}, map[string]any{"coins": 10.0, "ext_blocks": []any{9.0, "x", 0.0, 3.0}}, bank, time.Now(), false)
	if b := out["ext_blocks"].([]any); len(b) != 1 || b[0] != 0.0 {
		t.Fatalf("khối lạ lọt qua: %v", b)
	}
	if out, _ = guardAfter(old, map[string]any{"coins": 2100.0}, 0, false); len(out["ext_blocks"].([]any)) != 1 {
		t.Fatalf("mất khối cũ: %v", out)
	}
}

// Mặc đồ: giá trị không phải chuỗi (mảng, đối tượng) không được đi vòng qua kiểm tra.
func TestGuardEquipType(t *testing.T) {
	out, vs := guardAfter(map[string]any{}, map[string]any{"equip": map[string]any{"a": []any{"do_la"}, "b": nil, "c": 5.0}}, 0, false)
	if eq := out["equip"].(map[string]any); len(vs) != 2 || eq["a"] != nil || eq["c"] != nil {
		t.Fatalf("mặc đồ sai kiểu: %v %v", vs, eq)
	}
}

// Hạn mức lưu trong database: lưu nhiều lần qua API, mua bán xen giữa, cũng không được thêm.
func TestGuardSaved(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, nil)
	if _, err := s.db.Exec(context.Background(), `DELETE FROM profiles WHERE account_id=$1`, a.ID); err != nil {
		t.Fatal(err)
	}
	rev := int64(0)
	var last profileResp
	for i := 0; i < 8; i++ {
		r := httptest.NewRequest("PUT", "/v1/profile", jsonBody(map[string]any{"rev": rev, "data": map[string]any{"coins": 1e8, "stock": map[string]any{"spring": 500, "potion": 500}}}))
		r.Header.Set("Authorization", "Bearer "+accessTok(t, s, a.ID))
		w := httptest.NewRecorder()
		if err := s.handlePutProfile(w, r); err != nil {
			t.Fatal(err)
		}
		last = profileResp{}
		if json.Unmarshal(w.Body.Bytes(), &last); w.Code != 200 {
			t.Fatalf("lưu %d: %d %s", i, w.Code, w.Body)
		}
		rev = last.Rev
	}
	if c, _ := num(last.Data["coins"]); c < 2500 || c > 2600 { // + vài 💧 theo thời gian chạy test
		t.Fatalf("in tiền qua nhiều lần lưu: %v", last.Data)
	}
	if st := last.Data["stock"].(map[string]any); st["spring"].(float64) > 7 || st["potion"].(float64) != 0 {
		t.Fatalf("in vật phẩm: %v", st)
	}
}

func TestRateLimiterNil(t *testing.T) {
	var rl *rateLimiter
	if !rl.allow("x") {
		t.Fatal("không cấu hình = không giới hạn")
	}
}
