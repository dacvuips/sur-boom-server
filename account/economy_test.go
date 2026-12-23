package main

// Kiểm thử Siêu Thị / ví / Chợ với Postgres thật. Cần TEST_DATABASE_URL (database RỖNG riêng cho test — bảng bị xoá):
//   docker run -d --rm --name bom-test-pg -e POSTGRES_PASSWORD=test -p 127.0.0.1:5439:5432 postgres:16-alpine
//   TEST_DATABASE_URL=postgres://postgres:test@127.0.0.1:5439/postgres?sslmode=disable go test ./...
// Không có biến này thì các test ở đây được bỏ qua.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testDB(t *testing.T) *server {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("không có TEST_DATABASE_URL")
	}
	ctx := context.Background()
	db, err := openDB(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	// database test: xoá sạch rồi migrate lại từ đầu
	if _, err := db.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	s := testServer()
	s.db = db
	return s
}

var accSeq atomic.Int64

// newAcc tạo tài khoản + hồ sơ ban đầu.
func newAcc(t *testing.T, s *server, data map[string]any) accountRow {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("u%d_%d", time.Now().UnixNano()%1e6, accSeq.Add(1))
	var id int64
	if err := s.db.QueryRow(ctx, `INSERT INTO accounts(username, password_hash, nickname) VALUES ($1,'x',$1) RETURNING id`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(data)
	if _, err := s.db.Exec(ctx, `INSERT INTO profiles(account_id, rev, data) VALUES ($1, 1, $2)`, id, b); err != nil {
		t.Fatal(err)
	}
	return accountRow{ID: id, Username: name}
}

func loadProf(t *testing.T, s *server, id int64) *gameProfile {
	t.Helper()
	ctx := context.Background()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	p, err := lockProfile(ctx, tx, id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func ledgerCount(t *testing.T, s *server, id int64, kind string) int {
	var n int
	s.db.QueryRow(context.Background(), `SELECT count(*) FROM shop_ledger WHERE account_id=$1 AND kind=$2`, id, kind).Scan(&n)
	return n
}

func isCode(err error, want *apiError) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Code == want.Code
}

// món đồ trang trí rẻ nhất + một vật phẩm dùng được trong bảng giá
func pickItems(t *testing.T) (own, stock catItem) {
	for _, it := range shopCatalog.items {
		if it.stock() {
			if stock.ID == "" || it.ID < stock.ID {
				stock = it
			}
		} else if it.Price > 0 && (own.ID == "" || it.ID < own.ID) {
			own = it
		}
	}
	if own.ID == "" || stock.ID == "" {
		t.Fatal("bảng giá thiếu món")
	}
	return
}

func TestShopBuySell(t *testing.T) {
	s := testDB(t)
	own, stock := pickItems(t)
	a := newAcc(t, s, map[string]any{"coins": own.Price + stock.Price*3, "owned": []any{}, "equip": map[string]any{}, "stock": map[string]any{}})
	req := httptest.NewRequest("POST", "/v1/shop/buy", nil)

	p, err := s.shopBuy(req, a, shopReq{Item: own.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !p.hasOwned(own.ID) || p.equip()[own.EquipKey] != own.ID || p.num("coins") != stock.Price*3 || p.rev != 2 {
		t.Fatalf("mua đồ trang trí sai: %+v", p.data)
	}
	if _, err := s.shopBuy(req, a, shopReq{Item: own.ID}); !isCode(err, errOwned) {
		t.Fatalf("mua lại món đã có: %v", err)
	}
	if p, err = s.shopBuy(req, a, shopReq{Item: stock.ID, Qty: 3}); err != nil || p.stock(stock.StockKey) != 3 || p.num("coins") != 0 {
		t.Fatalf("mua vật phẩm: %v %+v", err, p)
	}
	// hết tiền: không đổi gì
	if _, err := s.shopBuy(req, a, shopReq{Item: stock.ID}); !isCode(err, errNoMoney) {
		t.Fatalf("mua khi hết tiền: %v", err)
	}
	if _, err := s.shopBuy(req, a, shopReq{Item: "khong_co"}); !isCode(err, errNoItem) {
		t.Fatalf("món lạ: %v", err)
	}
	if _, err := s.shopBuy(req, a, shopReq{Item: own.ID, Qty: 2}); !isCode(err, errBadQty) {
		t.Fatalf("2 cái đồ trang trí: %v", err)
	}
	if got := loadProf(t, s, a.ID); got.rev != 3 || got.stock(stock.StockKey) != 3 {
		t.Fatalf("lỗi làm đổi hồ sơ: rev %d", got.rev)
	}
	if n := ledgerCount(t, s, a.ID, "shop_buy"); n != 2 {
		t.Fatalf("nhật ký mua: %d dòng", n)
	}

	// bán lại cho Siêu Thị: 25% giá, bỏ mặc
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/shop/sell", jsonBody(map[string]any{"item": own.ID}))
	r.Header.Set("Authorization", "Bearer "+accessTok(t, s, a.ID))
	if err := s.handleShopSell(w, r); err != nil {
		t.Fatal(err)
	}
	got := loadProf(t, s, a.ID)
	if got.hasOwned(own.ID) || got.equip()[own.EquipKey] != nil || got.num("coins") != maxi64(1, own.Price*sellBackPercent/100) {
		t.Fatalf("bán lại sai: %+v", got.data)
	}
}

func TestWalletExchange(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{"coins": 1000, "xu": 0, "cash": 3})
	ex := func(from string, n int64) error {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/", jsonBody(map[string]any{"from": from, "n": n}))
		r.Header.Set("Authorization", "Bearer "+accessTok(t, s, a.ID))
		return s.handleExchange(w, r)
	}
	if err := ex("coins", 50); err != nil {
		t.Fatal(err)
	}
	if err := ex("cash", 2); err != nil {
		t.Fatal(err)
	}
	if err := ex("coins", 51); !isCode(err, errNoMoney) {
		t.Fatalf("đổi quá số 💧: %v", err)
	}
	p := loadProf(t, s, a.ID)
	if p.num("coins") != 1000-50*shopCatalog.XuDrops || p.num("cash") != 1 || p.num("xu") != 50+2*shopCatalog.XuPerCash {
		t.Fatalf("đổi tiền sai: %+v", p.data)
	}
	// không phải GM: không nạp thử được
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/", jsonBody(map[string]any{"n": shopCatalog.Topup[0]}))
	r.Header.Set("Authorization", "Bearer "+accessTok(t, s, a.ID))
	if err := s.handleTopup(w, r); !isCode(err, errGMOnly) {
		t.Fatalf("người thường nạp thử: %v", err)
	}
}

func TestMarketFlow(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	own, stock := pickItems(t)
	seller := newAcc(t, s, map[string]any{"xu": 0, "owned": []any{own.ID}, "equip": map[string]any{own.EquipKey: own.ID}, "stock": map[string]any{stock.StockKey: 5}})
	buyer := newAcc(t, s, map[string]any{"xu": 100000, "owned": []any{}, "stock": map[string]any{}})
	lo, hi := priceBounds(own.Price)
	sl, _ := priceBounds(stock.Price)

	if _, _, err := s.marketPost(ctx, seller, postReq{Kind: "own", Item: own.ID, Qty: 1, Price: hi + 1, Pitch: "rẻ"}); err == nil {
		t.Fatal("giá quá trần vẫn đăng được")
	}
	if _, _, err := s.marketPost(ctx, seller, postReq{Kind: "own", Item: own.ID, Qty: 1, Price: lo, Pitch: "  "}); !isCode(err, errNoPitch) {
		t.Fatalf("thiếu lời rao: %v", err)
	}
	p, id, err := s.marketPost(ctx, seller, postReq{Kind: "own", Item: own.ID, Qty: 1, Price: lo, Pitch: "Đồ đẹp giá mềm"})
	if err != nil {
		t.Fatal(err)
	}
	if p.hasOwned(own.ID) || p.equip()[own.EquipKey] != nil {
		t.Fatal("đăng bán mà đồ vẫn trong hồ sơ / đang mặc")
	}
	if _, _, err := s.marketPost(ctx, seller, postReq{Kind: "own", Item: own.ID, Qty: 1, Price: lo, Pitch: "x"}); !isCode(err, errNotOwned) {
		t.Fatalf("đăng 2 lần cùng món: %v", err)
	}
	sid := int64(0)
	if _, sid, err = s.marketPost(ctx, seller, postReq{Kind: "stock", Item: stock.StockKey, Qty: 4, Price: sl, Pitch: "kim"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.marketBuy(ctx, seller, idReq{ID: id}); !isCode(err, errOwnList) {
		t.Fatalf("tự mua tin của mình: %v", err)
	}
	if _, err := s.marketCancel(ctx, buyer, id); !isCode(err, errNotSeller) {
		t.Fatalf("gỡ tin người khác: %v", err)
	}
	// mua đồ trang trí
	bp, err := s.marketBuy(ctx, buyer, idReq{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	if !bp.hasOwned(own.ID) || bp.num("xu") != 100000-lo {
		t.Fatalf("người mua: %+v", bp.data)
	}
	if _, err := s.marketBuy(ctx, buyer, idReq{ID: id}); !isCode(err, errGone) {
		t.Fatalf("mua tin đã bán: %v", err)
	}
	// mua 2 / 4 vật phẩm, version cũ bị từ chối
	if _, err := s.marketBuy(ctx, buyer, idReq{ID: sid, Qty: 2, Version: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.marketBuy(ctx, buyer, idReq{ID: sid, Qty: 1, Version: 1}); !isCode(err, errChanged) {
		t.Fatalf("version cũ: %v", err)
	}
	if _, err := s.marketBuy(ctx, buyer, idReq{ID: sid, Qty: 3}); !isCode(err, errBadQty) {
		t.Fatalf("mua quá số còn lại: %v", err)
	}
	// người bán gỡ phần còn lại -> về túi
	sp, err := s.marketCancel(ctx, seller, sid)
	if err != nil {
		t.Fatal(err)
	}
	if sp.stock(stock.StockKey) != 1+2 {
		t.Fatalf("gỡ tin: còn %d", sp.stock(stock.StockKey))
	}
	// hộp thu: (lo - phí) + (6 - phí)
	want := (lo - feeOf(lo)) + (2*sl - feeOf(2*sl))
	m, _ := s.mailOf(ctx, seller.ID)
	if m.Xu != want {
		t.Fatalf("hộp thu %d, muốn %d", m.Xu, want)
	}
	sp, got, err := s.marketClaim(ctx, seller)
	if err != nil || got.Xu != want || sp.num("xu") != want {
		t.Fatalf("nhận hộp thu: %v %+v", err, got)
	}
	if m, _ = s.mailOf(ctx, seller.ID); m.Xu != 0 {
		t.Fatal("hộp thu chưa về 0")
	}
	if ledgerCount(t, s, buyer.ID, "market_buy") != 2 || ledgerCount(t, s, seller.ID, "market_sale") != 2 {
		t.Fatal("thiếu nhật ký chợ")
	}
	bp = loadProf(t, s, buyer.ID)
	if bp.num("xu") != 100000-lo-2*sl || bp.stock(stock.StockKey) != 2 {
		t.Fatalf("người mua cuối: %+v", bp.data)
	}
}

// Hai (nhiều) người cùng bấm mua một món: đúng một người được, tiền chỉ trừ một lần, người bán chỉ nhận một lần.
func TestMarketDoubleBuy(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	own, stock := pickItems(t)
	for round := 0; round < 10; round++ {
		seller := newAcc(t, s, map[string]any{"owned": []any{own.ID}})
		_, id, err := s.marketPost(ctx, seller, postReq{Kind: "own", Item: own.ID, Qty: 1, Price: 50, Pitch: "chỉ một cái"})
		if err != nil {
			t.Fatal(err)
		}
		buyers := []accountRow{newAcc(t, s, map[string]any{"xu": 1000}), newAcc(t, s, map[string]any{"xu": 1000})}
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, len(buyers))
		for i, b := range buyers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = s.marketBuy(ctx, b, idReq{ID: id})
			}()
		}
		close(start)
		wg.Wait()
		ok := 0
		for i, err := range errs {
			p := loadProf(t, s, buyers[i].ID)
			if err == nil {
				ok++
				if !p.hasOwned(own.ID) || p.num("xu") != 950 {
					t.Fatalf("người mua được: %+v", p.data)
				}
			} else {
				if !isCode(err, errGone) {
					t.Fatalf("người thứ hai nhận lỗi lạ: %v", err)
				}
				if p.hasOwned(own.ID) || p.num("xu") != 1000 {
					t.Fatalf("người mua hụt bị đổi hồ sơ: %+v", p.data)
				}
			}
		}
		if ok != 1 {
			t.Fatalf("vòng %d: %d người mua được (muốn 1)", round, ok)
		}
		if m, _ := s.mailOf(ctx, seller.ID); m.Xu != 50-feeOf(50) {
			t.Fatalf("người bán nhận %d", m.Xu)
		}
	}

	// 8 người tranh 3 vật phẩm: đúng 3 người được
	seller := newAcc(t, s, map[string]any{"stock": map[string]any{stock.StockKey: 3}})
	sl, _ := priceBounds(stock.Price)
	_, id, err := s.marketPost(ctx, seller, postReq{Kind: "stock", Item: stock.StockKey, Qty: 3, Price: sl, Pitch: "3 cái"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var won atomic.Int32
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		b := newAcc(t, s, map[string]any{"xu": sl})
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := s.marketBuy(ctx, b, idReq{ID: id}); err == nil {
				won.Add(1)
			} else if !isCode(err, errGone) {
				t.Errorf("lỗi lạ: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if won.Load() != 3 {
		t.Fatalf("%d người mua được 3 món", won.Load())
	}
	if m, _ := s.mailOf(ctx, seller.ID); m.Xu != 3*(sl-feeOf(sl)) {
		t.Fatalf("người bán nhận %d", m.Xu)
	}
}

func TestMarketExpireAndClaim(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	own, _ := pickItems(t)
	seller := newAcc(t, s, map[string]any{"owned": []any{own.ID}})
	_, id, err := s.marketPost(ctx, seller, postReq{Kind: "own", Item: own.ID, Qty: 1, Price: 50, Pitch: "hết hạn"})
	if err != nil {
		t.Fatal(err)
	}
	s.db.Exec(ctx, `UPDATE market_listings SET expires_at = now() - interval '1 minute' WHERE id=$1`, id)
	buyer := newAcc(t, s, map[string]any{"xu": 1000})
	if _, err := s.marketBuy(ctx, buyer, idReq{ID: id}); !isCode(err, errGone) {
		t.Fatalf("mua tin hết hạn: %v", err)
	}
	if n, err := s.expireListings(ctx); err != nil || n != 1 {
		t.Fatalf("dọn tin hết hạn: %d %v", n, err)
	}
	m, _ := s.mailOf(ctx, seller.ID)
	if len(m.Goods) != 1 || m.Goods[0].ID != own.ID {
		t.Fatalf("đồ chưa về hộp thu: %+v", m)
	}
	p, got, err := s.marketClaim(ctx, seller)
	if err != nil || len(got.Goods) != 1 || !p.hasOwned(own.ID) {
		t.Fatalf("nhận đồ: %v %+v", err, got)
	}
}

// Hồ sơ game gửi lên (PUT /v1/profile) không thêm được đồ do server giữ.
func TestGuardItems(t *testing.T) {
	own, stock := pickItems(t)
	old := map[string]any{"owned": []any{own.ID}, "stock": map[string]any{stock.StockKey: 2.0}, "equip": map[string]any{}}
	sent := map[string]any{"owned": []any{own.ID, "tu_them"}, "stock": map[string]any{stock.StockKey: 500.0, "dart": 500.0},
		"equip": map[string]any{own.EquipKey: own.ID, "x": "chua_mua"}}
	out, vs := guardAfter(old, sent, time.Minute, false)
	if len(out["owned"].([]any)) != 1 {
		t.Fatalf("tự thêm đồ: %v", out["owned"])
	}
	if st := out["stock"].(map[string]any); st[stock.StockKey] != int64(2) || st["dart"] != int64(stockBase+stockPerMin) {
		t.Fatalf("tự cộng vật phẩm: %v", st)
	}
	if eq := out["equip"].(map[string]any); eq[own.EquipKey] != own.ID || eq["x"] != nil {
		t.Fatalf("mặc đồ chưa có: %v", eq)
	}
	if len(vs) != 4 {
		t.Fatalf("muốn 4 vi phạm: %v", vs)
	}
	// dùng bớt vật phẩm / xoá: được
	out, vs = guardAfter(old, map[string]any{"stock": map[string]any{}}, 0, false)
	if len(vs) != 0 || len(out["stock"].(map[string]any)) != 0 {
		t.Fatalf("xoá vật phẩm bị chặn: %v %v", vs, out["stock"])
	}
}

func jsonBody(v any) *strings.Reader {
	b, _ := json.Marshal(v)
	return strings.NewReader(string(b))
}

func accessTok(t *testing.T, s *server, id int64) string {
	t.Helper()
	tok, err := s.signToken(accountRow{ID: id}, "access", s.cfg.JWTAudience, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func maxi64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
