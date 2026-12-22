package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Chợ giữa người chơi (giá bằng Xu, phí 5% trừ vào tiền người bán):
//   GET  /v1/market               {me, listings, stalls, mail}
//   POST /v1/market/post          {kind, item, qty, price, pitch}   đăng bán: đồ bị giữ khỏi hồ sơ -> {rev, data, id}
//   POST /v1/market/cancel        {id}                              gỡ tin: đồ về hồ sơ (đã có lại món đó -> hộp thu)
//   POST /v1/market/buy           {id, qty, version?}               mua: Xu trừ ở hồ sơ người mua, tiền vào hộp thu người bán
//   POST /v1/market/claim         {}                                nhận tiền + đồ trong hộp thu
//   POST /v1/market/title         {title}                           chủ đề gian hàng
// Chống mua trùng: tin bị khoá dòng (SELECT ... FOR UPDATE) trong giao dịch mua; người thứ hai chờ rồi thấy tin đã
// hết / đã đổi. version tăng mỗi lần tin đổi; client gửi version thì tin đã đổi sẽ bị từ chối (409 changed).
// Người chơi được gọi theo "u<id>" (không lộ tên đăng nhập).

const (
	marketFee      = 0.05
	marketMaxOpen  = 12
	marketLife     = 48 * time.Hour
	marketPriceMin = 0.3 // so với giá Siêu Thị
	marketPriceMax = 5.0
	marketPriceCap = 9999999
	marketTitleLen = 40
	marketPitchLen = 60
	marketMaxList  = 1000 // số tin tối đa trả về một lần
)

var (
	errGone      = newErr(http.StatusConflict, "gone", "Tin này không còn")
	errChanged   = newErr(http.StatusConflict, "changed", "Tin vừa thay đổi, xem lại trước khi mua")
	errOwnList   = newErr(http.StatusConflict, "own_listing", "Đây là tin của bạn")
	errBadPrice  = newErr(http.StatusBadRequest, "bad_price", "Giá nằm ngoài khoảng cho phép")
	errNoPitch   = newErr(http.StatusBadRequest, "no_pitch", "Hãy viết lời rao cho tin đăng")
	errTooMany   = newErr(http.StatusConflict, "too_many", "Bạn chỉ được đăng tối đa 12 tin")
	errNotSeller = newErr(http.StatusForbidden, "not_seller", "Không phải tin của bạn")
)

func userKey(id int64) string { return "u" + strconv.FormatInt(id, 10) }

// priceBounds: khoảng giá (Xu) cho MỘT đơn vị — giống MarketService.price_bounds bên game.
func priceBounds(shopPrice int64) (int64, int64) {
	if shopPrice <= 0 {
		return 1, marketPriceCap
	}
	lo := max(1, int64(math.Ceil(float64(shopPrice)*marketPriceMin/float64(shopCatalog.XuDrops)-0.001)))
	hi := max(lo, int64(math.Floor(float64(shopPrice)*marketPriceMax/float64(shopCatalog.XuDrops)+0.001)))
	return lo, min(hi, marketPriceCap)
}

func feeOf(total int64) int64 { return int64(math.Round(float64(total) * marketFee)) }

func cleanLine(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if utf8.RuneCountInString(s) > n {
		s = string([]rune(s)[:n])
	}
	return strings.TrimSpace(s)
}

type goodsView struct {
	K  string `json:"k"`
	ID string `json:"id"`
	N  int64  `json:"n"`
}

type listingView struct {
	ID      int64     `json:"id"`
	Seller  string    `json:"seller"`
	Name    string    `json:"name"`
	Goods   goodsView `json:"goods"`
	Price   int64     `json:"price"`
	Pitch   string    `json:"pitch"`
	Created float64   `json:"created"`
	Expires float64   `json:"expires"`
	Version int       `json:"v"`
}

type stallView struct {
	Name  string `json:"name"`
	Title string `json:"title"`
}

type mailView struct {
	Xu    int64       `json:"xu"`
	Goods []goodsView `json:"goods"`
}

const listingCols = `l.id, l.seller_id, COALESCE(a.nickname, 'Khách'), l.kind, l.item, l.qty, l.price, l.pitch, l.created_at, l.expires_at, l.version`

func scanListing(row pgx.Row) (listingView, int64, error) {
	var l listingView
	var seller int64
	var created, expires time.Time
	err := row.Scan(&l.ID, &seller, &l.Name, &l.Goods.K, &l.Goods.ID, &l.Goods.N, &l.Price, &l.Pitch, &created, &expires, &l.Version)
	l.Seller = userKey(seller)
	l.Created = float64(created.UnixMilli()) / 1000
	l.Expires = float64(expires.UnixMilli()) / 1000
	return l, seller, err
}

func listingByID(ctx context.Context, q pgx.Tx, id int64) (listingView, error) {
	l, _, err := scanListing(q.QueryRow(ctx, `SELECT `+listingCols+` FROM market_listings l JOIN accounts a ON a.id = l.seller_id WHERE l.id=$1`, id))
	return l, err
}

func (s *server) handleMarket(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	out := struct {
		Me       string               `json:"me"`
		Listings []listingView        `json:"listings"`
		Stalls   map[string]stallView `json:"stalls"`
		Mail     mailView             `json:"mail"`
		Fee      float64              `json:"fee"`
		Max      int                  `json:"max_listings"`
	}{Me: userKey(a.ID), Listings: []listingView{}, Stalls: map[string]stallView{}, Mail: mailView{Goods: []goodsView{}}, Fee: marketFee, Max: marketMaxOpen}
	rows, err := s.db.Query(ctx, `SELECT `+listingCols+` FROM market_listings l JOIN accounts a ON a.id = l.seller_id
		WHERE l.status='open' AND l.expires_at > now() ORDER BY l.created_at DESC LIMIT $1`, marketMaxList)
	if err != nil {
		return err
	}
	for rows.Next() {
		l, _, err := scanListing(rows)
		if err != nil {
			rows.Close()
			return err
		}
		out.Listings = append(out.Listings, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// chủ đề gian hàng của người đang bán + của chính mình
	rows, err = s.db.Query(ctx, `SELECT a.id, COALESCE(a.nickname, 'Khách'), COALESCE(st.title, '') FROM accounts a
		LEFT JOIN market_stalls st ON st.account_id = a.id
		WHERE a.id = $1 OR a.id IN (SELECT seller_id FROM market_listings WHERE status='open' AND expires_at > now())`, a.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var st stallView
		if err := rows.Scan(&id, &st.Name, &st.Title); err != nil {
			rows.Close()
			return err
		}
		out.Stalls[userKey(id)] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if out.Mail, err = s.mailOf(ctx, a.ID); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

type queryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func mailOfQ(ctx context.Context, q queryer, id int64) (mailView, error) {
	m := mailView{Goods: []goodsView{}}
	err := q.QueryRow(ctx, `SELECT xu FROM market_mail WHERE account_id=$1`, id).Scan(&m.Xu)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return m, err
	}
	rows, err := q.Query(ctx, `SELECT kind, item, qty FROM market_mail_goods WHERE account_id=$1 ORDER BY id`, id)
	if err != nil {
		return m, err
	}
	defer rows.Close()
	for rows.Next() {
		var g goodsView
		if err := rows.Scan(&g.K, &g.ID, &g.N); err != nil {
			return m, err
		}
		m.Goods = append(m.Goods, g)
	}
	return m, rows.Err()
}

func (s *server) mailOf(ctx context.Context, id int64) (mailView, error) {
	return mailOfQ(ctx, s.db, id)
}

func mailMsg(m mailView) map[string]any {
	return map[string]any{"t": "market_mail", "xu": m.Xu, "goods": len(m.Goods)}
}

// ---------------------------------------------------------------- đăng bán

type postReq struct {
	Kind  string `json:"kind"`
	Item  string `json:"item"`
	Qty   int64  `json:"qty"`
	Price int64  `json:"price"`
	Pitch string `json:"pitch"`
}

func (s *server) handleMarketPost(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req postReq
	if err := readJSON(r, &req, 2048); err != nil {
		return err
	}
	p, id, err := s.marketPost(r.Context(), a, req)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"rev": p.rev, "data": p.data, "id": id})
}

func (s *server) marketPost(ctx context.Context, a accountRow, req postReq) (*gameProfile, int64, error) {
	if s.isGM(a) {
		return nil, 0, errGMBlocked // GM mua miễn phí -> không được đem bán
	}
	it, ok := shopCatalog.goods(req.Kind, req.Item)
	if !ok {
		return nil, 0, errNoItem
	}
	if req.Qty < 1 || req.Qty > 9999 || (req.Kind == "own" && req.Qty != 1) {
		return nil, 0, errBadQty
	}
	lo, hi := priceBounds(it.Price)
	if req.Price < lo || req.Price > hi {
		return nil, 0, newErr(http.StatusBadRequest, "bad_price", fmt.Sprintf("Giá phải từ %d đến %d Xu", lo, hi))
	}
	pitch := cleanLine(req.Pitch, marketPitchLen)
	if pitch == "" {
		return nil, 0, errNoPitch
	}
	var p *gameProfile
	var id int64
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		if p, err = lockProfile(ctx, tx, a.ID); err != nil { // khoá hồ sơ trước: 2 lần đăng cùng lúc xếp hàng
			return err
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM market_listings WHERE seller_id=$1 AND status='open' AND expires_at > now()`, a.ID).Scan(&open); err != nil {
			return err
		}
		if open >= marketMaxOpen {
			return errTooMany
		}
		if !p.takeGoods(req.Kind, it, req.Qty) {
			return errNotOwned
		}
		if err := p.save(ctx, tx); err != nil {
			return err
		}
		goodsID := it.ID
		if req.Kind == "stock" {
			goodsID = it.StockKey
		}
		if err := tx.QueryRow(ctx, `INSERT INTO market_listings(seller_id, kind, item, qty, price, pitch, expires_at)
			VALUES ($1,$2,$3,$4,$5,$6, now() + $7::interval) RETURNING id`,
			a.ID, req.Kind, goodsID, req.Qty, req.Price, pitch, fmt.Sprintf("%d seconds", int(marketLife.Seconds()))).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO market_stalls(account_id) VALUES ($1) ON CONFLICT DO NOTHING`, a.ID); err != nil {
			return err
		}
		if err := writeLedger(ctx, tx, a.ID, ledgerRow{Kind: "market_post", Item: req.Kind + ":" + goodsID, Qty: req.Qty, ListingID: id}); err != nil {
			return err
		}
		l, err := listingByID(ctx, tx, id)
		if err != nil {
			return err
		}
		var title string
		tx.QueryRow(ctx, `SELECT title FROM market_stalls WHERE account_id=$1`, a.ID).Scan(&title)
		if err := notify(ctx, tx, 0, map[string]any{"t": "market", "ev": "new", "listing": l, "title": title}); err != nil {
			return err
		}
		return notify(ctx, tx, a.ID, p.walletMsg())
	})
	return p, id, err
}

// ---------------------------------------------------------------- gỡ tin

type idReq struct {
	ID      int64 `json:"id"`
	Qty     int64 `json:"qty"`
	Version int   `json:"version"`
}

func (s *server) handleMarketCancel(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req idReq
	if err := readJSON(r, &req, 256); err != nil {
		return err
	}
	p, err := s.marketCancel(r.Context(), a, req.ID)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, p.resp())
}

func (s *server) marketCancel(ctx context.Context, a accountRow, id int64) (*gameProfile, error) {
	var p *gameProfile
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var seller, qty int64
		var kind, item, status string
		err := tx.QueryRow(ctx, `SELECT seller_id, kind, item, qty, status FROM market_listings WHERE id=$1 FOR UPDATE`, id).
			Scan(&seller, &kind, &item, &qty, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return errGone
		}
		if err != nil {
			return err
		}
		if seller != a.ID {
			return errNotSeller
		}
		if status != "open" {
			return errGone
		}
		if p, err = lockProfile(ctx, tx, a.ID); err != nil {
			return err
		}
		it, ok := shopCatalog.goods(kind, item)
		if !ok || !p.giveGoods(kind, it, qty) { // đã mua lại món đó (hoặc món bị bỏ khỏi Siêu Thị) -> hộp thu
			if _, err := tx.Exec(ctx, `INSERT INTO market_mail_goods(account_id, kind, item, qty) VALUES ($1,$2,$3,$4)`, a.ID, kind, item, qty); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE market_listings SET status='cancelled', version=version+1 WHERE id=$1`, id); err != nil {
			return err
		}
		if err := p.save(ctx, tx); err != nil {
			return err
		}
		if err := writeLedger(ctx, tx, a.ID, ledgerRow{Kind: "market_cancel", Item: kind + ":" + item, Qty: qty, ListingID: id}); err != nil {
			return err
		}
		if err := notify(ctx, tx, 0, map[string]any{"t": "market", "ev": "gone", "id": id}); err != nil {
			return err
		}
		return notify(ctx, tx, a.ID, p.walletMsg())
	})
	return p, err
}

// ---------------------------------------------------------------- mua

func (s *server) handleMarketBuy(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req idReq
	if err := readJSON(r, &req, 256); err != nil {
		return err
	}
	p, err := s.marketBuy(r.Context(), a, req)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, p.resp())
}

func (s *server) marketBuy(ctx context.Context, a accountRow, req idReq) (*gameProfile, error) {
	n := req.Qty
	if n == 0 {
		n = 1
	}
	if n < 1 {
		return nil, errBadQty
	}
	var p *gameProfile
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		// 1) khoá tin: người mua thứ hai chờ ở đây tới khi người thứ nhất xong, rồi đọc số lượng / trạng thái mới
		var seller, qty, price int64
		var kind, item, status string
		var version int
		var expires time.Time
		err := tx.QueryRow(ctx, `SELECT seller_id, kind, item, qty, price, status, version, expires_at FROM market_listings WHERE id=$1 FOR UPDATE`, req.ID).
			Scan(&seller, &kind, &item, &qty, &price, &status, &version, &expires)
		if errors.Is(err, pgx.ErrNoRows) {
			return errGone
		}
		if err != nil {
			return err
		}
		if status != "open" || qty <= 0 || !expires.After(time.Now()) {
			return errGone
		}
		if req.Version != 0 && req.Version != version {
			return errChanged
		}
		if seller == a.ID {
			return errOwnList
		}
		if n > qty {
			return errBadQty
		}
		it, ok := shopCatalog.goods(kind, item)
		if !ok {
			return errNoItem
		}
		// 2) khoá hồ sơ người mua
		if p, err = lockProfile(ctx, tx, a.ID); err != nil {
			return err
		}
		if kind == "own" && p.hasOwned(it.ID) {
			return errOwned
		}
		total := price * n
		if p.num("xu") < total {
			return errNoMoney
		}
		p.setNum("xu", p.num("xu")-total)
		p.giveGoods(kind, it, n)
		if err := p.save(ctx, tx); err != nil {
			return err
		}
		// 3) tin: bớt số lượng (hết thì 'sold'); tiền (trừ phí) vào hộp thu người bán
		left := qty - n
		status = "open"
		if left == 0 {
			status = "sold"
		}
		if _, err := tx.Exec(ctx, `UPDATE market_listings SET qty=$2, status=$3, version=version+1 WHERE id=$1`, req.ID, left, status); err != nil {
			return err
		}
		net := total - feeOf(total)
		if _, err := tx.Exec(ctx, `INSERT INTO market_mail(account_id, xu) VALUES ($1,$2)
			ON CONFLICT (account_id) DO UPDATE SET xu = market_mail.xu + EXCLUDED.xu`, seller, net); err != nil {
			return err
		}
		tag := kind + ":" + item
		if err := writeLedger(ctx, tx, a.ID, ledgerRow{Kind: "market_buy", Item: tag, Qty: n, DXu: -total, ListingID: req.ID, OtherID: seller}); err != nil {
			return err
		}
		// người bán: hồ sơ không đổi, d_xu = tiền vào hộp thu (đã trừ phí)
		if err := writeLedger(ctx, tx, seller, ledgerRow{Kind: "market_sale", Item: tag, Qty: n, DXu: net, ListingID: req.ID, OtherID: a.ID}); err != nil {
			return err
		}
		ev := map[string]any{"t": "market", "ev": "qty", "id": req.ID, "n": left, "v": version + 1}
		if left == 0 {
			ev = map[string]any{"t": "market", "ev": "gone", "id": req.ID}
		}
		if err := notify(ctx, tx, 0, ev); err != nil {
			return err
		}
		m, err := mailOfQ(ctx, tx, seller)
		if err != nil {
			return err
		}
		sold := mailMsg(m)
		sold["sold"] = map[string]any{"id": req.ID, "n": n, "xu": net}
		if err := notify(ctx, tx, seller, sold); err != nil {
			return err
		}
		return notify(ctx, tx, a.ID, p.walletMsg())
	})
	return p, err
}

// ---------------------------------------------------------------- hộp thu

func (s *server) handleMarketClaim(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req struct{}
	if err := readJSON(r, &req, 64); err != nil {
		return err
	}
	p, got, err := s.marketClaim(r.Context(), a)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"rev": p.rev, "data": p.data, "xu": got.Xu, "goods": len(got.Goods)})
}

func (s *server) marketClaim(ctx context.Context, a accountRow) (*gameProfile, mailView, error) {
	var p *gameProfile
	got := mailView{}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		got = mailView{}
		// thứ tự khoá: hồ sơ rồi hộp thu (giống mua: tin -> hồ sơ người mua -> hộp thu người bán)
		if p, err = lockProfile(ctx, tx, a.ID); err != nil {
			return err
		}
		var xu int64
		err = tx.QueryRow(ctx, `SELECT xu FROM market_mail WHERE account_id=$1 FOR UPDATE`, a.ID).Scan(&xu)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if xu > 0 {
			if _, err := tx.Exec(ctx, `UPDATE market_mail SET xu=0 WHERE account_id=$1`, a.ID); err != nil {
				return err
			}
			p.setNum("xu", min(p.num("xu")+xu, int64(counterRules["xu"].max)))
			got.Xu = xu
		}
		rows, err := tx.Query(ctx, `SELECT id, kind, item, qty FROM market_mail_goods WHERE account_id=$1 ORDER BY id FOR UPDATE`, a.ID)
		if err != nil {
			return err
		}
		type mg struct {
			id int64
			g  goodsView
		}
		var list []mg
		for rows.Next() {
			var m mg
			if err := rows.Scan(&m.id, &m.g.K, &m.g.ID, &m.g.N); err != nil {
				rows.Close()
				return err
			}
			list = append(list, m)
		}
		rows.Close()
		for _, m := range list {
			it, ok := shopCatalog.goods(m.g.K, m.g.ID)
			if !ok || !p.giveGoods(m.g.K, it, m.g.N) {
				continue // đồ trang trí đã có rồi -> ở lại hộp
			}
			if _, err := tx.Exec(ctx, `DELETE FROM market_mail_goods WHERE id=$1`, m.id); err != nil {
				return err
			}
			got.Goods = append(got.Goods, m.g)
		}
		if got.Xu == 0 && len(got.Goods) == 0 {
			return nil // không có gì: không đổi rev
		}
		if err := p.save(ctx, tx); err != nil {
			return err
		}
		if err := writeLedger(ctx, tx, a.ID, ledgerRow{Kind: "market_claim", Qty: int64(len(got.Goods)), DXu: got.Xu}); err != nil {
			return err
		}
		m, err := mailOfQ(ctx, tx, a.ID)
		if err != nil {
			return err
		}
		if err := notify(ctx, tx, a.ID, mailMsg(m)); err != nil {
			return err
		}
		return notify(ctx, tx, a.ID, p.walletMsg())
	})
	return p, got, err
}

// ---------------------------------------------------------------- chủ đề gian hàng

func (s *server) handleMarketTitle(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req struct {
		Title string `json:"title"`
	}
	if err := readJSON(r, &req, 512); err != nil {
		return err
	}
	title := cleanLine(req.Title, marketTitleLen)
	err = s.inTx(r.Context(), func(tx pgx.Tx) error {
		ctx := r.Context()
		if _, err := tx.Exec(ctx, `INSERT INTO market_stalls(account_id, title) VALUES ($1,$2)
			ON CONFLICT (account_id) DO UPDATE SET title=EXCLUDED.title`, a.ID, title); err != nil {
			return err
		}
		return notify(ctx, tx, 0, map[string]any{"t": "market", "ev": "stall", "seller": userKey(a.ID), "title": title})
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"title": title})
}

// ---------------------------------------------------------------- tin hết hạn

// expireListings: tin quá 48 giờ -> đồ về hộp thu người bán. Chạy định kỳ; SKIP LOCKED để không chờ giao dịch mua đang chạy.
func (s *server) expireListings(ctx context.Context) (int, error) {
	n := 0
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		n = 0
		rows, err := tx.Query(ctx, `SELECT id, seller_id, kind, item, qty FROM market_listings
			WHERE status='open' AND expires_at <= now() ORDER BY id LIMIT 200 FOR UPDATE SKIP LOCKED`)
		if err != nil {
			return err
		}
		type ex struct {
			id, seller, qty int64
			kind, item      string
		}
		var list []ex
		for rows.Next() {
			var e ex
			if err := rows.Scan(&e.id, &e.seller, &e.kind, &e.item, &e.qty); err != nil {
				rows.Close()
				return err
			}
			list = append(list, e)
		}
		rows.Close()
		sellers := map[int64]bool{}
		for _, e := range list {
			if _, err := tx.Exec(ctx, `UPDATE market_listings SET status='expired', version=version+1 WHERE id=$1`, e.id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO market_mail_goods(account_id, kind, item, qty) VALUES ($1,$2,$3,$4)`, e.seller, e.kind, e.item, e.qty); err != nil {
				return err
			}
			if err := writeLedger(ctx, tx, e.seller, ledgerRow{Kind: "market_expire", Item: e.kind + ":" + e.item, Qty: e.qty, ListingID: e.id}); err != nil {
				return err
			}
			if err := notify(ctx, tx, 0, map[string]any{"t": "market", "ev": "gone", "id": e.id}); err != nil {
				return err
			}
			sellers[e.seller] = true
			n++
		}
		for id := range sellers {
			m, err := mailOfQ(ctx, tx, id)
			if err != nil {
				return err
			}
			if err := notify(ctx, tx, id, mailMsg(m)); err != nil {
				return err
			}
		}
		return nil
	})
	return n, err
}

func (s *server) expireLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		if _, err := s.expireListings(ctx); err != nil && ctx.Err() == nil {
			log.Printf("chợ: dọn tin hết hạn: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
