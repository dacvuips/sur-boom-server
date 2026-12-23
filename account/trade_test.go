package main

import (
	"context"
	"testing"
)

// Giao dịch trực tiếp 2 người (trade.go) với Postgres thật — cần TEST_DATABASE_URL như economy_test.go.
func TestTradeSwap(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	own, stock := pickItems(t)
	a := newAcc(t, s, map[string]any{"xu": 500, "owned": []any{own.ID}, "equip": map[string]any{"hat": own.ID}, "stock": map[string]any{}})
	b := newAcc(t, s, map[string]any{"xu": 100, "owned": []any{}, "stock": map[string]any{stock.StockKey: 5}})
	revA, revB := loadProf(t, s, a.ID).rev, loadProf(t, s, b.ID).rev

	// a đưa đồ trang trí + 200 Xu, b đưa 3 vật phẩm
	req := tradeReq{TID: "tid-phien-1", A: a.ID, B: b.ID,
		GiveA: tradeOffer{Items: []tradeGood{{K: "own", ID: own.ID, N: 1}}, Xu: 200},
		GiveB: tradeOffer{Items: []tradeGood{{K: "stock", ID: stock.StockKey, N: 3}}}}
	if err := s.trade(ctx, req); err != nil {
		t.Fatal(err)
	}
	pa, pb := loadProf(t, s, a.ID), loadProf(t, s, b.ID)
	if pa.hasOwned(own.ID) || !pb.hasOwned(own.ID) {
		t.Fatalf("đồ trang trí chưa sang tay: a=%v b=%v", pa.owned(), pb.owned())
	}
	if pa.equip()["hat"] != nil {
		t.Fatalf("a đưa món đang mặc thì phải tự tháo: %v", pa.equip())
	}
	if pa.num("xu") != 300 || pb.num("xu") != 300 {
		t.Fatalf("Xu sai: a=%d b=%d", pa.num("xu"), pb.num("xu"))
	}
	if pa.stock(stock.StockKey) != 3 || pb.stock(stock.StockKey) != 2 {
		t.Fatalf("vật phẩm sai: a=%d b=%d", pa.stock(stock.StockKey), pb.stock(stock.StockKey))
	}
	if pa.rev <= revA || pb.rev <= revB {
		t.Fatal("rev phải tăng (máy đang giữ bản cũ sẽ tải lại)")
	}
	if ledgerCount(t, s, a.ID, "trade_out") != 2 || ledgerCount(t, s, b.ID, "trade_in") != 2 || ledgerCount(t, s, a.ID, "trade_in") != 1 {
		t.Fatal("nhật ký giao dịch thiếu dòng")
	}

	// gọi lại CÙNG mã phiên (server phòng gọi lại vì mạng chập chờn): không đổi đồ lần hai, cũng không báo lỗi
	if err := s.trade(ctx, req); err != nil {
		t.Fatalf("gọi lại cùng tid phải trả OK: %v", err)
	}
	if p := loadProf(t, s, b.ID); p.num("xu") != 300 || p.stock(stock.StockKey) != 2 {
		t.Fatalf("gọi lại cùng tid mà hồ sơ vẫn đổi: xu=%d stock=%d", p.num("xu"), p.stock(stock.StockKey))
	}

	// đổi lại món a không còn (phiên khác): huỷ cả, không bên nào đổi gì
	req.TID = "tid-phien-2"
	if err := s.trade(ctx, req); !isCode(err, errNotEnough) {
		t.Fatalf("muốn not_enough, được %v", err)
	}
	if loadProf(t, s, b.ID).num("xu") != 300 || loadProf(t, s, b.ID).stock(stock.StockKey) != 2 {
		t.Fatal("giao dịch hỏng mà hồ sơ vẫn bị đổi")
	}

	// b đã có đồ trang trí đó → a không thể đưa thêm (a mua lại trước)
	_, err := s.db.Exec(ctx, `UPDATE profiles SET data = jsonb_set(data, '{owned}', $2::jsonb) WHERE account_id=$1`, a.ID, `["`+own.ID+`"]`)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.trade(ctx, tradeReq{TID: "tid-phien-owned", A: a.ID, B: b.ID, GiveA: tradeOffer{Items: []tradeGood{{K: "own", ID: own.ID, N: 1}}}}); !isCode(err, errOwned) {
		t.Fatalf("muốn owned, được %v", err)
	}

	// thiếu mã phiên: từ chối
	if err := s.trade(ctx, tradeReq{A: a.ID, B: b.ID, GiveA: tradeOffer{Xu: 1}}); !isCode(err, errTradeID) {
		t.Fatalf("muốn bad_trade_id, được %v", err)
	}

	// tài khoản GM không được giao dịch (trước đây chỉ máy người chơi tự chặn)
	gmAcc, err2 := s.accountByID(context.Background(), a.ID)
	if err2 != nil {
		t.Fatal(err2)
	}
	s.cfg.GMAccounts = []string{gmAcc.Username}
	if err := s.trade(ctx, tradeReq{TID: "tid-gm-phien", A: a.ID, B: b.ID, GiveB: tradeOffer{Xu: 1}}); !isCode(err, errGMBlocked) {
		t.Fatalf("muốn gm_blocked, được %v", err)
	}
	s.cfg.GMAccounts = nil

	// kiểm hình thức
	for name, r := range map[string]tradeReq{
		"tự đổi":         {TID: "tid-hinh-thuc", A: a.ID, B: a.ID, GiveA: tradeOffer{Xu: 1}},
		"rỗng":           {TID: "tid-hinh-thuc", A: a.ID, B: b.ID},
		"xu âm":          {TID: "tid-hinh-thuc", A: a.ID, B: b.ID, GiveA: tradeOffer{Xu: -5}},
		"món lạ":         {TID: "tid-hinh-thuc", A: a.ID, B: b.ID, GiveA: tradeOffer{Items: []tradeGood{{K: "own", ID: "khong_co", N: 1}}}},
		"trùng món":      {TID: "tid-hinh-thuc", A: a.ID, B: b.ID, GiveB: tradeOffer{Items: []tradeGood{{K: "stock", ID: stock.StockKey, N: 1}, {K: "stock", ID: stock.StockKey, N: 1}}}},
		"đồ trang trí 2": {TID: "tid-hinh-thuc", A: a.ID, B: b.ID, GiveA: tradeOffer{Items: []tradeGood{{K: "own", ID: own.ID, N: 2}}}},
	} {
		if err := s.trade(ctx, r); err == nil {
			t.Fatalf("%s: phải bị từ chối", name)
		}
	}
}
