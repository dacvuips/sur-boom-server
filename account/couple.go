package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// Cặp đôi (bom-godot/scripts/social/couple_window.gd): ngỏ lời với một người BẠN bằng nhẫn, người kia nhận lời thì thành đôi.
//   GET  /v1/couple                      -> {partner:{id,name}|null, ring, days, marks:[{day, rw, done}], out:{id,name,ring,back}|null, in:[{id,name,ring}]}
//   POST /v1/couple/propose {id, ring}   ngỏ lời: nhẫn rời túi, nằm ở couple_requests
//   POST /v1/couple/cancel               rút lời ngỏ / lấy lại nhẫn khi bị từ chối
//   POST /v1/couple/answer  {id, ok}     nhận lời / từ chối
//   POST /v1/couple/break                chia tay (một bên là đủ; nhẫn không trả lại)
//   POST /v1/couple/prize   {slot}       quà kỷ niệm mốc ngày thứ slot (100 / 200 / 365 / 730); mỗi mốc một lần cho mỗi tài khoản
// Chỉ đổi túi đồ của CHÍNH người gọi (nhẫn bị từ chối do người gửi tự lấy lại), nên không đụng hồ sơ người đang chơi ở máy khác.
// Người kia biết ngay qua {"t":"couple","ev":"req|yes|no|gone"}.

var coupleRings = []string{"ring_heart", "ring_rainbow", "ring_rose"}

const maxProposals = 20 // lời ngỏ đang chờ tối đa của một người

type coupleMark struct {
	Day int         `json:"day"`
	Rw  []eventGift `json:"rw"`
}

type coupleConf struct {
	Couple []coupleMark `json:"couple"`
}

func (c *coupleConf) check(gifts func(where string, g []eventGift) error) error {
	for i, m := range c.Couple {
		if m.Day < 2 || (i > 0 && m.Day <= c.Couple[i-1].Day) {
			return errors.New("couple: mốc ngày phải tăng dần")
		}
		if err := gifts(fmt.Sprintf("couple %d ngày", m.Day), m.Rw); err != nil {
			return err
		}
	}
	if len(c.Couple) == 0 {
		return errors.New("couple: thiếu mốc")
	}
	for _, r := range coupleRings {
		if _, ok := shopCatalog.byStock[r]; !ok || !serverStock[r] || !noTrade[r] {
			return fmt.Errorf("couple: nhẫn %q phải có trong catalog, serverStock và noTrade", r)
		}
	}
	return nil
}

var (
	errCoupleTaken  = newErr(http.StatusConflict, "couple_taken", "Một trong hai người đã có đôi")
	errCoupleFriend = newErr(http.StatusConflict, "couple_friend", "Hai người phải là bạn bè trước")
	errCoupleWait   = newErr(http.StatusConflict, "couple_wait", "Bạn đang chờ một câu trả lời khác")
	errCoupleRing   = newErr(http.StatusConflict, "couple_ring", "Bạn chưa có nhẫn này")
	errCoupleNone   = newErr(http.StatusNotFound, "couple_none", "Không còn lời ngỏ này")
	errCoupleBreak  = newErr(http.StatusConflict, "couple_break", "Hai người đang là một đôi — chia tay trước rồi mới xoá bạn")
	errCoupleFull   = newErr(http.StatusConflict, "couple_full", "Người này đang có quá nhiều lời ngỏ")
)

type coupleState struct {
	Got []int `json:"got"` // mốc đã nhận quà (cả đời tài khoản, đổi người không nhận lại)
}

type coupleRow struct {
	partner int64
	name    string
	ring    string
	since   time.Time
}

func readCouple(ctx context.Context, tx pgx.Tx, id int64) (coupleRow, bool, error) {
	var c coupleRow
	err := tx.QueryRow(ctx, `SELECT c.partner_id, `+friendNameExpr+`, c.ring, c.since FROM couples c JOIN accounts a ON a.id = c.partner_id
		WHERE c.account_id = $1`, id).Scan(&c.partner, &c.name, &c.ring, &c.since)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

// coupleDays: ngày thứ mấy bên nhau (ngày nhận lời = 1), theo lịch Việt Nam.
func coupleDays(since, now time.Time) int {
	d := func(t time.Time) int64 { return (t.Unix() + 7*3600) / 86400 }
	return int(d(now)-d(since)) + 1
}

func coupleInfo(ctx context.Context, tx pgx.Tx, id int64, now time.Time) (map[string]any, error) {
	out := map[string]any{"partner": nil, "ring": "", "days": 0, "out": nil, "in": []map[string]any{}}
	var st coupleState
	if err := lockEvent(ctx, tx, id, "couple", &st); err != nil {
		return nil, err
	}
	c, ok, err := readCouple(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if ok {
		out["partner"], out["ring"], out["days"] = friendRow{ID: c.partner, Name: c.name}, c.ring, coupleDays(c.since, now)
	}
	marks := []map[string]any{}
	for _, m := range eventCfg.Couple {
		marks = append(marks, map[string]any{"day": m.Day, "rw": m.Rw, "done": slices.Contains(st.Got, m.Day)})
	}
	out["marks"] = marks
	rows, err := tx.Query(ctx, `SELECT q.from_id = $1, a.id, `+friendNameExpr+`, q.ring, q.back FROM couple_requests q
		JOIN accounts a ON a.id = CASE WHEN q.from_id = $1 THEN q.to_id ELSE q.from_id END
		WHERE q.from_id = $1 OR (q.to_id = $1 AND NOT q.back) ORDER BY q.created_at`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	in := []map[string]any{}
	for rows.Next() {
		var mine, back bool
		var o int64
		var name, ring string
		if err := rows.Scan(&mine, &o, &name, &ring, &back); err != nil {
			return nil, err
		}
		m := map[string]any{"id": o, "name": name, "ring": ring, "back": back}
		if mine {
			out["out"] = m
		} else {
			in = append(in, m)
		}
	}
	out["in"] = in
	return out, rows.Err()
}

func (s *server) handleCouple(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	var out map[string]any
	if err := s.inTx(r.Context(), func(tx pgx.Tx) error {
		var err error
		out, err = coupleInfo(r.Context(), tx, a.ID, eventNow())
		return err
	}); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

func coupleNotify(ctx context.Context, tx pgx.Tx, to, me int64, ev string) error {
	name, err := nameByID(ctx, tx, me)
	if err != nil {
		return err
	}
	return notify(ctx, tx, to, map[string]any{"t": "couple", "ev": ev, "id": me, "name": name})
}

func anyCoupled(ctx context.Context, tx pgx.Tx, a, b int64) error {
	n, err := countRow(ctx, tx, `SELECT count(*) FROM couples WHERE account_id IN ($1, $2)`, a, b)
	if err == nil && n > 0 {
		err = errCoupleTaken
	}
	return err
}

func isFriend(ctx context.Context, tx pgx.Tx, a, b int64) error {
	n, err := countRow(ctx, tx, `SELECT count(*) FROM friends WHERE account_id=$1 AND friend_id=$2`, a, b)
	if err == nil && n == 0 {
		err = errCoupleFriend
	}
	return err
}

func coupleDone(ctx context.Context, tx pgx.Tx, id int64, now time.Time, g []eventGift) (claimed, error) {
	info, err := coupleInfo(ctx, tx, id, now)
	return claimed{gifts: g, extra: info}, err
}

func claimPropose(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, now time.Time) (claimed, error) {
	me := p.accountID
	if req.ID == me || req.ID <= 0 || !slices.Contains(coupleRings, req.Ring) {
		return claimed{}, errBadRequest
	}
	if err := isFriend(ctx, tx, me, req.ID); err != nil {
		return claimed{}, err
	}
	if err := anyCoupled(ctx, tx, me, req.ID); err != nil {
		return claimed{}, err
	}
	n, err := countRow(ctx, tx, `SELECT count(*) FROM couple_requests WHERE to_id=$1 AND NOT back`, req.ID)
	if err != nil {
		return claimed{}, err
	}
	if n >= maxProposals {
		return claimed{}, errCoupleFull
	}
	if n, err = countRow(ctx, tx, `SELECT count(*) FROM couple_requests WHERE from_id=$1`, me); err != nil {
		return claimed{}, err
	} else if n > 0 {
		return claimed{}, errCoupleWait
	}
	if p.stock(req.Ring) < 1 {
		return claimed{}, errCoupleRing
	}
	tag, err := tx.Exec(ctx, `INSERT INTO couple_requests(from_id, to_id, ring) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, me, req.ID, req.Ring)
	if err != nil {
		return claimed{}, err
	}
	if tag.RowsAffected() == 0 {
		return claimed{}, errCoupleWait
	}
	p.addStock(req.Ring, -1)
	if err := writeLedger(ctx, tx, me, ledgerRow{Kind: "couple_ring", Item: req.Ring, Qty: -1}); err != nil {
		return claimed{}, err
	}
	if err := coupleNotify(ctx, tx, req.ID, me, "req"); err != nil {
		return claimed{}, err
	}
	return coupleDone(ctx, tx, me, now, nil)
}

func claimCancel(ctx context.Context, tx pgx.Tx, p *gameProfile, _ eventReq, now time.Time) (claimed, error) {
	var to int64
	var ring string
	var back bool
	err := tx.QueryRow(ctx, `DELETE FROM couple_requests WHERE from_id=$1 RETURNING to_id, ring, back`, p.accountID).Scan(&to, &ring, &back)
	if errors.Is(err, pgx.ErrNoRows) {
		return claimed{}, errCoupleNone
	}
	if err != nil {
		return claimed{}, err
	}
	if !back {
		if err := coupleNotify(ctx, tx, to, p.accountID, "gone"); err != nil {
			return claimed{}, err
		}
	}
	return coupleDone(ctx, tx, p.accountID, now, []eventGift{{Item: ring, N: 1}})
}

func claimAnswer(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, now time.Time) (claimed, error) {
	me := p.accountID
	var ring string
	err := tx.QueryRow(ctx, `SELECT ring FROM couple_requests WHERE from_id=$1 AND to_id=$2 AND NOT back FOR UPDATE`, req.ID, me).Scan(&ring)
	if errors.Is(err, pgx.ErrNoRows) {
		return claimed{}, errCoupleNone
	}
	if err != nil {
		return claimed{}, err
	}
	if !req.OK {
		if _, err := tx.Exec(ctx, `UPDATE couple_requests SET back=true WHERE from_id=$1`, req.ID); err != nil {
			return claimed{}, err
		}
		if err := coupleNotify(ctx, tx, req.ID, me, "no"); err != nil {
			return claimed{}, err
		}
		return coupleDone(ctx, tx, me, now, nil)
	}
	if err := isFriend(ctx, tx, me, req.ID); err != nil {
		return claimed{}, err
	}
	// khoá chính của couples chặn ghép đôi hai lần, kể cả khi hai lời nhận tới cùng lúc
	tag, err := tx.Exec(ctx, `INSERT INTO couples(account_id, partner_id, ring, since)
		SELECT x, y, $3, $4::timestamptz FROM (VALUES (LEAST($1::bigint,$2::bigint), GREATEST($1::bigint,$2::bigint)), (GREATEST($1::bigint,$2::bigint), LEAST($1::bigint,$2::bigint))) v(x, y)
		ON CONFLICT DO NOTHING`, me, req.ID, ring, now)
	if err != nil {
		return claimed{}, err
	}
	if tag.RowsAffected() != 2 {
		return claimed{}, errCoupleTaken
	}
	if _, err := tx.Exec(ctx, `DELETE FROM couple_requests WHERE from_id=$1`, req.ID); err != nil {
		return claimed{}, err
	}
	// mọi lời ngỏ khác dính tới hai người: trả nhẫn cho người gửi
	if _, err := tx.Exec(ctx, `UPDATE couple_requests SET back=true WHERE from_id IN ($1,$2) OR to_id IN ($1,$2)`, me, req.ID); err != nil {
		return claimed{}, err
	}
	if err := coupleNotify(ctx, tx, req.ID, me, "yes"); err != nil {
		return claimed{}, err
	}
	return coupleDone(ctx, tx, me, now, nil)
}

func claimBreak(ctx context.Context, tx pgx.Tx, p *gameProfile, _ eventReq, now time.Time) (claimed, error) {
	c, ok, err := readCouple(ctx, tx, p.accountID)
	if err != nil {
		return claimed{}, err
	}
	if !ok {
		return claimed{}, errCoupleNone
	}
	if _, err := tx.Exec(ctx, `DELETE FROM couples WHERE account_id IN ($1,$2)`, p.accountID, c.partner); err != nil {
		return claimed{}, err
	}
	if err := coupleNotify(ctx, tx, c.partner, p.accountID, "gone"); err != nil {
		return claimed{}, err
	}
	return coupleDone(ctx, tx, p.accountID, now, nil)
}

func claimCouplePrize(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, now time.Time) (claimed, error) {
	c, ok, err := readCouple(ctx, tx, p.accountID)
	if err != nil {
		return claimed{}, err
	}
	if !ok {
		return claimed{}, errCoupleNone
	}
	i := slices.IndexFunc(eventCfg.Couple, func(m coupleMark) bool { return m.Day == req.Slot })
	if i < 0 {
		return claimed{}, errBadRequest
	}
	var st coupleState
	if err := lockEvent(ctx, tx, p.accountID, "couple", &st); err != nil {
		return claimed{}, err
	}
	if slices.Contains(st.Got, req.Slot) {
		return claimed{}, errEventClaimed
	}
	if coupleDays(c.since, now) < req.Slot {
		return claimed{}, errEventEarly
	}
	st.Got = append(st.Got, req.Slot)
	if err := saveEvent(ctx, tx, p.accountID, "couple", st); err != nil {
		return claimed{}, err
	}
	return coupleDone(ctx, tx, p.accountID, now, eventCfg.Couple[i].Rw)
}

func (s *server) routeCouple(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/couple", wrap(s.handleCouple))
	for path, fn := range map[string]eventClaim{"propose": claimPropose, "cancel": claimCancel, "answer": claimAnswer, "break": claimBreak, "prize": claimCouplePrize} {
		h := s.eventAct("couple", fn)
		if path == "propose" { // ngỏ lời rồi rút lại liên tục = làm phiền máy người kia
			act := h
			h = func(w http.ResponseWriter, r *http.Request) error {
				a, err := s.requireAccount(r)
				if err != nil {
					return err
				}
				if !s.nagRL.allow(a.Username) {
					return errRateLimited
				}
				return act(w, r)
			}
		}
		mux.HandleFunc("POST /v1/couple/"+path, wrap(h))
	}
}
