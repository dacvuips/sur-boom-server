package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
)

// Giao dịch trực tiếp giữa 2 người chơi (bấm vào người khác trong sảnh → 🤝 Giao dịch).
// Server phòng (rooms/trade.go) giữ phiên: mời, chấp nhận, bày đồ, khoá, xác nhận. Khi cả hai xác nhận, nó gọi
//   POST /internal/trade   (header X-Internal-Secret = MATCHD_SECRET; Caddy chặn /internal/* từ ngoài)
//   {tid, a, b, give_a: {items: [{k, id, n}], xu}, give_b: {...}}
// `tid` = mã phiên của server phòng, ghi vào bảng trade_log: gọi lại CÙNG tid (hết giờ / mạng chập chờn) thì không
// đổi đồ lần hai, chỉ trả OK — nhờ vậy server phòng gọi lại được mà hai bên không mất đồ hai lần.
// Ở đây đổi MỘT LẦN trong một giao dịch Postgres: khoá 2 hồ sơ (theo thứ tự id, tránh deadlock), lấy đồ / Xu của
// từng bên rồi trao cho bên kia; thiếu món nào thì huỷ cả, không bên nào mất gì. Mỗi bên nhận tin "wallet" (rev mới)
// → máy tự tải lại hồ sơ (SaveData.on_wallet).

const (
	tradeMaxItems = 8
	tradeMaxStock = 9999
	tradeMaxXu    = 1_000_000_000
)

var (
	errTradeSelf  = newErr(http.StatusBadRequest, "trade_self", "Không thể giao dịch với chính mình")
	errTradeEmpty = newErr(http.StatusBadRequest, "trade_empty", "Chưa có gì để đổi")
	errNotEnough  = newErr(http.StatusConflict, "not_enough", "Không đủ đồ / Xu để đổi")
	errTradeID    = newErr(http.StatusBadRequest, "bad_trade_id", "Thiếu mã phiên giao dịch")
	errForbidden  = newErr(http.StatusForbidden, "forbidden", "Không được phép")
)

type tradeGood struct {
	K  string `json:"k"`
	ID string `json:"id"`
	N  int64  `json:"n"`
}

type tradeOffer struct {
	Items []tradeGood `json:"items"`
	Xu    int64       `json:"xu"`
}

type tradeReq struct {
	TID   string     `json:"tid"`
	A     int64      `json:"a"`
	B     int64      `json:"b"`
	GiveA tradeOffer `json:"give_a"`
	GiveB tradeOffer `json:"give_b"`
}

// check: kiểm hình thức (số món, số lượng, mã có trong Siêu Thị) — chưa đụng hồ sơ.
func (o tradeOffer) check() error {
	if len(o.Items) > tradeMaxItems || o.Xu < 0 || o.Xu > tradeMaxXu {
		return errBadQty
	}
	seen := map[string]bool{}
	for _, g := range o.Items {
		if g.K != "own" && g.K != "stock" {
			return errNoItem
		}
		if _, ok := shopCatalog.goods(g.K, g.ID); !ok {
			return errNoItem
		}
		if (g.K == "own" && g.N != 1) || g.N < 1 || g.N > tradeMaxStock || seen[g.K+":"+g.ID] {
			return errBadQty
		}
		seen[g.K+":"+g.ID] = true
	}
	return nil
}

func (o tradeOffer) empty() bool { return len(o.Items) == 0 && o.Xu == 0 }

// tradeSwap đổi đồ giữa 2 hồ sơ đang khoá. Lỗi giữa chừng thì hồ sơ đã bị sửa dở — gọi trong giao dịch để rollback.
func tradeSwap(pa, pb *gameProfile, ga, gb tradeOffer) error {
	take := func(p *gameProfile, o tradeOffer) error {
		for _, g := range o.Items {
			it, _ := shopCatalog.goods(g.K, g.ID)
			if !p.takeGoods(g.K, it, g.N) {
				return errNotEnough
			}
		}
		if p.num("xu") < o.Xu {
			return errNotEnough
		}
		p.setNum("xu", p.num("xu")-o.Xu)
		return nil
	}
	give := func(p *gameProfile, o tradeOffer) error {
		for _, g := range o.Items {
			it, _ := shopCatalog.goods(g.K, g.ID)
			if !p.giveGoods(g.K, it, g.N) {
				return errOwned // đồ trang trí: bên nhận đã có món này
			}
		}
		p.setNum("xu", p.num("xu")+o.Xu)
		return nil
	}
	if err := take(pa, ga); err != nil {
		return err
	}
	if err := take(pb, gb); err != nil {
		return err
	}
	if err := give(pb, ga); err != nil {
		return err
	}
	return give(pa, gb)
}

func (s *server) handleInternalTrade(w http.ResponseWriter, r *http.Request) error {
	sec := s.cfg.InternalSecret
	if sec == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Internal-Secret")), []byte(sec)) != 1 {
		return errForbidden
	}
	var req tradeReq
	if err := readJSON(r, &req, 16<<10); err != nil {
		return err
	}
	if err := s.trade(r.Context(), req); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) trade(ctx context.Context, req tradeReq) error {
	if req.A <= 0 || req.B <= 0 {
		return errBadRequest
	}
	if req.A == req.B {
		return errTradeSelf
	}
	if err := req.GiveA.check(); err != nil {
		return err
	}
	if err := req.GiveB.check(); err != nil {
		return err
	}
	if req.GiveA.empty() && req.GiveB.empty() {
		return errTradeEmpty
	}
	if len(req.TID) < 8 || len(req.TID) > 64 {
		return errTradeID
	}
	// Tài khoản GM mua miễn phí trong Siêu Thị -> không được đem đồ ra giao dịch (như shop.go / market.go).
	// Trước đây chỉ máy người chơi tự chặn (Inventory.gm_blocked) nên sửa máy là lách được.
	for _, id := range []int64{req.A, req.B} {
		acc, err := s.accountByID(ctx, id)
		if err != nil {
			return err
		}
		if s.isGM(acc) {
			return errGMBlocked
		}
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var fresh bool // không có dòng trả về = phiên này đã ghi rồi (gọi lại lần hai) -> không đổi gì nữa
		if err := tx.QueryRow(ctx, `INSERT INTO trade_log(trade_id, a_id, b_id) VALUES ($1,$2,$3)
			ON CONFLICT (trade_id) DO NOTHING RETURNING true`, req.TID, req.A, req.B).Scan(&fresh); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		first, second := req.A, req.B
		if second < first {
			first, second = second, first
		}
		p1, err := lockProfile(ctx, tx, first)
		if err != nil {
			return err
		}
		p2, err := lockProfile(ctx, tx, second)
		if err != nil {
			return err
		}
		pa, pb := p1, p2
		if pa.accountID != req.A {
			pa, pb = p2, p1
		}
		if err := tradeSwap(pa, pb, req.GiveA, req.GiveB); err != nil {
			return err
		}
		for _, p := range []*gameProfile{pa, pb} {
			if err := p.save(ctx, tx); err != nil {
				return err
			}
		}
		// nhật ký: mỗi món một dòng ở cả 2 tài khoản (âm = đưa đi, dương = nhận về)
		logSide := func(giver, getter int64, o tradeOffer) error {
			for _, g := range o.Items {
				tag := g.K + ":" + g.ID
				if err := writeLedger(ctx, tx, giver, ledgerRow{Kind: "trade_out", Item: tag, Qty: g.N, OtherID: getter}); err != nil {
					return err
				}
				if err := writeLedger(ctx, tx, getter, ledgerRow{Kind: "trade_in", Item: tag, Qty: g.N, OtherID: giver}); err != nil {
					return err
				}
			}
			if o.Xu > 0 {
				if err := writeLedger(ctx, tx, giver, ledgerRow{Kind: "trade_out", Item: "xu", DXu: -o.Xu, OtherID: getter}); err != nil {
					return err
				}
				if err := writeLedger(ctx, tx, getter, ledgerRow{Kind: "trade_in", Item: "xu", DXu: o.Xu, OtherID: giver}); err != nil {
					return err
				}
			}
			return nil
		}
		if err := logSide(req.A, req.B, req.GiveA); err != nil {
			return err
		}
		if err := logSide(req.B, req.A, req.GiveB); err != nil {
			return err
		}
		if err := notify(ctx, tx, pa.accountID, pa.walletMsg()); err != nil {
			return err
		}
		return notify(ctx, tx, pb.accountID, pb.walletMsg())
	})
}
