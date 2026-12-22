package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Phần chung của Siêu Thị / ví / Chợ: sửa hồ sơ (bảng profiles) trong một giao dịch Postgres có khoá dòng,
// tăng rev (máy đang giữ bản cũ mà PUT /v1/profile sẽ nhận 409 và lấy bản mới), ghi nhật ký shop_ledger và
// báo realtime qua pg_notify (server phòng rooms/ LISTEN kênh notifyChannel rồi đẩy tới người chơi).

const notifyChannel = "bom_market"

// gameProfile: hồ sơ đang khoá trong giao dịch.
type gameProfile struct {
	accountID int64
	rev       int64
	data      map[string]any
}

// lockProfile khoá (FOR UPDATE) hồ sơ của tài khoản; chưa có thì tạo rỗng.
func lockProfile(ctx context.Context, tx pgx.Tx, accountID int64) (*gameProfile, error) {
	p := &gameProfile{accountID: accountID}
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT rev, data FROM profiles WHERE account_id=$1 FOR UPDATE`, accountID).Scan(&p.rev, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := tx.Exec(ctx, `INSERT INTO profiles(account_id) VALUES ($1) ON CONFLICT DO NOTHING`, accountID); err != nil {
			return nil, err
		}
		err = tx.QueryRow(ctx, `SELECT rev, data FROM profiles WHERE account_id=$1 FOR UPDATE`, accountID).Scan(&p.rev, &raw)
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &p.data); err != nil {
		return nil, err
	}
	if p.data == nil {
		p.data = map[string]any{}
	}
	return p, nil
}

// save ghi hồ sơ, tăng rev.
func (p *gameProfile) save(ctx context.Context, tx pgx.Tx) error {
	b, err := json.Marshal(p.data)
	if err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `UPDATE profiles SET rev=rev+1, data=$2, updated_at=now() WHERE account_id=$1 RETURNING rev`,
		p.accountID, b).Scan(&p.rev); err != nil {
		return err
	}
	return nil
}

// num đọc một bộ đếm (coins, xu, cash...) — thiếu thì lấy giá trị mặc định như game (counterRules.def).
func (p *gameProfile) num(field string) int64 {
	if v, ok := num(p.data[field]); ok {
		return int64(v)
	}
	return int64(counterRules[field].def)
}

func (p *gameProfile) setNum(field string, v int64) { p.data[field] = v }

func (p *gameProfile) owned() []string {
	var out []string
	if arr, ok := p.data["owned"].([]any); ok {
		for _, v := range arr {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func (p *gameProfile) hasOwned(id string) bool { return slices.Contains(p.owned(), id) }

func (p *gameProfile) setOwned(ids []string) {
	arr := make([]any, len(ids))
	for i, s := range ids {
		arr[i] = s
	}
	p.data["owned"] = arr
}

func (p *gameProfile) equip() map[string]any {
	m, ok := p.data["equip"].(map[string]any)
	if !ok {
		m = map[string]any{}
		p.data["equip"] = m
	}
	return m
}

// give / take: thêm / bớt một món (đồ trang trí: 1 cái; vật phẩm: n cái). take bỏ mặc món đó nếu đang mặc.
func (p *gameProfile) giveOwned(it catItem, wear bool) bool {
	if p.hasOwned(it.ID) {
		return false
	}
	p.setOwned(append(p.owned(), it.ID))
	if wear && it.EquipKey != "" {
		p.equip()[it.EquipKey] = it.ID
	}
	return true
}

func (p *gameProfile) takeOwned(id string) bool {
	ids := p.owned()
	i := slices.Index(ids, id)
	if i < 0 {
		return false
	}
	p.setOwned(slices.Delete(ids, i, i+1))
	eq := p.equip()
	for k, v := range eq {
		if v == id {
			eq[k] = nil
		}
	}
	return true
}

func (p *gameProfile) stockMap() map[string]any {
	m, ok := p.data["stock"].(map[string]any)
	if !ok {
		m = map[string]any{}
		p.data["stock"] = m
	}
	return m
}

func (p *gameProfile) stock(key string) int64 {
	v, _ := num(p.stockMap()[key])
	return int64(v)
}

func (p *gameProfile) addStock(key string, n int64) { p.stockMap()[key] = p.stock(key) + n }

// giveGoods / takeGoods: món chợ {kind, id, n}.
func (p *gameProfile) giveGoods(kind string, it catItem, n int64) bool {
	if kind == "own" {
		return n == 1 && p.giveOwned(it, false)
	}
	p.addStock(it.StockKey, n)
	return true
}

func (p *gameProfile) takeGoods(kind string, it catItem, n int64) bool {
	if kind == "own" {
		return n == 1 && p.takeOwned(it.ID)
	}
	if n <= 0 || p.stock(it.StockKey) < n {
		return false
	}
	p.addStock(it.StockKey, -n)
	return true
}

// walletMsg: tin realtime "số dư của mình đổi".
func (p *gameProfile) walletMsg() map[string]any {
	return map[string]any{"t": "wallet", "rev": p.rev, "coins": p.num("coins"), "xu": p.num("xu"), "cash": p.num("cash")}
}

func (p *gameProfile) resp() profileResp { return profileResp{Rev: p.rev, Data: p.data} }

// ledger ghi một dòng nhật ký.
type ledgerRow struct {
	Kind               string
	Item               string
	Qty                int64
	DCoins, DXu, DCash int64
	ListingID, OtherID int64
}

func writeLedger(ctx context.Context, tx pgx.Tx, accountID int64, l ledgerRow) error {
	_, err := tx.Exec(ctx, `INSERT INTO shop_ledger(account_id, kind, item, qty, d_coins, d_xu, d_cash, listing_id, other_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,NULLIF($8,0),NULLIF($9,0))`,
		accountID, l.Kind, l.Item, l.Qty, l.DCoins, l.DXu, l.DCash, l.ListingID, l.OtherID)
	return err
}

// notify gửi tin realtime khi giao dịch COMMIT (pg_notify trong giao dịch chỉ phát khi commit).
// to = 0: mọi người đang mở Chợ; to = id: riêng tài khoản đó.
func notify(ctx context.Context, tx pgx.Tx, to int64, msg map[string]any) error {
	b, err := json.Marshal(map[string]any{"to": to, "msg": msg})
	if err != nil {
		return err
	}
	if len(b) > 7900 { // giới hạn payload NOTIFY ~8000 byte
		log.Printf("notify: tin quá lớn (%d byte), bỏ", len(b))
		return nil
	}
	_, err = tx.Exec(ctx, `SELECT pg_notify($1, $2)`, notifyChannel, string(b))
	return err
}

// inTx chạy fn trong một giao dịch; deadlock / serialization thì thử lại (tối đa 3 lần).
func (s *server) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		err = func() error {
			tx, err := s.db.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx)
			if err := fn(tx); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}()
		var pe *pgconn.PgError
		if errors.As(err, &pe) && (pe.Code == "40P01" || pe.Code == "40001") {
			time.Sleep(time.Duration(20*(attempt+1)) * time.Millisecond)
			continue
		}
		return err
	}
	return err
}
