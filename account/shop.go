package main

import (
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"
)

// Siêu Thị và ví do server giữ (game không tự cộng / trừ tiền nữa):
//   POST /v1/shop/buy       {item, qty}       mua bằng 💧 theo catalog.json (đồ trang trí: 1 cái, mặc luôn; vật phẩm: qty cái)
//   POST /v1/shop/sell      {item, qty}       bán lại cho Siêu Thị: nhận sellBackPercent % giá 💧
//   POST /v1/wallet/exchange {from, n}        from "coins": nhận n Xu (trả n × xu_drops 💧); "cash": trả n Coin, nhận n × xu_per_cash Xu
//   POST /v1/wallet/topup   {n}               nạp thử Coin — chỉ tài khoản GM
// Mọi API trả {rev, data} = hồ sơ sau khi đổi (như GET /v1/profile).

const (
	// bán lại Siêu Thị: 1% giá gốc (rất thấp so với giá sàn Chợ 30% -> bán cho người chơi khác vẫn hơn hẳn).
	// Tính bằng số nguyên cho khớp đúng với máy người chơi (lobby_screen.gd), ít nhất 1 💧 mỗi món.
	sellBackPercent = 1
	maxBuyQty       = 99
)

var (
	errNoItem    = newErr(http.StatusNotFound, "no_item", "Không có món này")
	errOwned     = newErr(http.StatusConflict, "owned", "Bạn đã có món này")
	errNotOwned  = newErr(http.StatusConflict, "not_owned", "Bạn không có đủ món này")
	errNoMoney   = newErr(http.StatusConflict, "no_money", "Không đủ tiền")
	errBadQty    = newErr(http.StatusBadRequest, "bad_qty", "Số lượng không hợp lệ")
	errGMBlocked = newErr(http.StatusForbidden, "gm_blocked", "Tài khoản GM không được bán hay giao dịch")
	errGMOnly    = newErr(http.StatusForbidden, "gm_only", "Chỉ tài khoản GM được nạp thử")
)

type shopReq struct {
	Item string `json:"item"`
	Qty  int64  `json:"qty"`
}

// account đã xác thực + giới hạn tần suất thao tác tiền.
func (s *server) economyAccount(r *http.Request) (accountRow, error) {
	a, err := s.requireAccount(r)
	if err != nil {
		return a, err
	}
	if s.shopRL != nil && !s.shopRL.allow(a.Username) {
		return a, errRateLimited
	}
	return a, nil
}

func (s *server) handleShopBuy(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req shopReq
	if err := readJSON(r, &req, 1024); err != nil {
		return err
	}
	p, err := s.shopBuy(r, a, req)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, p.resp())
}

func (s *server) shopBuy(r *http.Request, a accountRow, req shopReq) (*gameProfile, error) {
	it, ok := shopCatalog.item(req.Item)
	if !ok {
		return nil, errNoItem
	}
	qty := req.Qty
	if qty == 0 {
		qty = 1
	}
	if qty < 1 || qty > maxBuyQty || (!it.stock() && qty != 1) {
		return nil, errBadQty
	}
	gm := s.isGM(a)
	cost := it.Price * qty
	if gm {
		cost = 0 // GM mua miễn phí (như bản trong máy)
	}
	var p *gameProfile
	err := s.inTx(r.Context(), func(tx pgx.Tx) error {
		var err error
		ctx := r.Context()
		if p, err = lockProfile(ctx, tx, a.ID); err != nil {
			return err
		}
		if !it.stock() && p.hasOwned(it.ID) {
			return errOwned
		}
		if p.num("coins") < cost {
			return errNoMoney
		}
		p.setNum("coins", p.num("coins")-cost)
		if it.stock() {
			p.addStock(it.StockKey, qty)
		} else {
			p.giveOwned(it, true) // mua xong mặc luôn
		}
		if err := p.save(ctx, tx); err != nil {
			return err
		}
		if err := writeLedger(ctx, tx, a.ID, ledgerRow{Kind: "shop_buy", Item: it.ID, Qty: qty, DCoins: -cost}); err != nil {
			return err
		}
		return notify(ctx, tx, a.ID, p.walletMsg())
	})
	return p, err
}

func (s *server) handleShopSell(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req shopReq
	if err := readJSON(r, &req, 1024); err != nil {
		return err
	}
	if s.isGM(a) {
		return errGMBlocked // GM mua miễn phí -> không cho bán lại ra 💧
	}
	it, ok := shopCatalog.item(req.Item)
	if !ok {
		return errNoItem
	}
	qty := req.Qty
	if qty == 0 {
		qty = 1
	}
	if qty < 1 || qty > 9999 || (!it.stock() && qty != 1) {
		return errBadQty
	}
	unit := it.Price * sellBackPercent / 100
	if unit < 1 {
		unit = 1
	}
	gain := unit * qty
	var p *gameProfile
	err = s.inTx(r.Context(), func(tx pgx.Tx) error {
		var err error
		ctx := r.Context()
		if p, err = lockProfile(ctx, tx, a.ID); err != nil {
			return err
		}
		kind := "own"
		if it.stock() {
			kind = "stock"
		}
		if !p.takeGoods(kind, it, qty) {
			return errNotOwned
		}
		p.setNum("coins", min(p.num("coins")+gain, int64(counterRules["coins"].max)))
		if err := p.save(ctx, tx); err != nil {
			return err
		}
		if err := writeLedger(ctx, tx, a.ID, ledgerRow{Kind: "shop_sell", Item: it.ID, Qty: qty, DCoins: gain}); err != nil {
			return err
		}
		return notify(ctx, tx, a.ID, p.walletMsg())
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, p.resp())
}

type exchangeReq struct {
	From string `json:"from"` // coins | cash
	N    int64  `json:"n"`
}

func (s *server) handleExchange(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req exchangeReq
	if err := readJSON(r, &req, 256); err != nil {
		return err
	}
	if req.N < 1 || req.N > 1e8 || (req.From != "coins" && req.From != "cash") {
		return errBadQty
	}
	var p *gameProfile
	err = s.inTx(r.Context(), func(tx pgx.Tx) error {
		var err error
		ctx := r.Context()
		if p, err = lockProfile(ctx, tx, a.ID); err != nil {
			return err
		}
		l := ledgerRow{Kind: "exchange", Item: req.From, Qty: req.N}
		if req.From == "coins" { // n Xu, trả n × xu_drops 💧
			cost := req.N * shopCatalog.XuDrops
			if p.num("coins") < cost {
				return errNoMoney
			}
			l.DCoins, l.DXu = -cost, req.N
		} else { // n Coin -> n × xu_per_cash Xu
			if p.num("cash") < req.N {
				return errNoMoney
			}
			l.DCash, l.DXu = -req.N, req.N*shopCatalog.XuPerCash
		}
		p.setNum("coins", p.num("coins")+l.DCoins)
		p.setNum("cash", p.num("cash")+l.DCash)
		p.setNum("xu", p.num("xu")+l.DXu)
		if err := p.save(ctx, tx); err != nil {
			return err
		}
		if err := writeLedger(ctx, tx, a.ID, l); err != nil {
			return err
		}
		return notify(ctx, tx, a.ID, p.walletMsg())
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, p.resp())
}

func (s *server) handleTopup(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req struct {
		N int64 `json:"n"`
	}
	if err := readJSON(r, &req, 256); err != nil {
		return err
	}
	if !s.isGM(a) {
		return errGMOnly // cổng thanh toán thật chưa có: chỉ GM nạp thử
	}
	if !slices.Contains(shopCatalog.Topup, req.N) {
		return errBadQty
	}
	var p *gameProfile
	err = s.inTx(r.Context(), func(tx pgx.Tx) error {
		var err error
		ctx := r.Context()
		if p, err = lockProfile(ctx, tx, a.ID); err != nil {
			return err
		}
		p.setNum("cash", p.num("cash")+req.N)
		if err := p.save(ctx, tx); err != nil {
			return err
		}
		if err := writeLedger(ctx, tx, a.ID, ledgerRow{Kind: "topup", Qty: req.N, DCash: req.N}); err != nil {
			return err
		}
		return notify(ctx, tx, a.ID, p.walletMsg())
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, p.resp())
}
