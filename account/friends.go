package main

// Bạn bè: danh sách bạn + lời mời kết bạn (bấm vào người chơi trong sảnh → ➕ Kết bạn).
//
//	GET  /v1/friends                 -> {"friends":[{id,name}], "incoming":[...], "outgoing":[...]}
//	POST /v1/friends/add    {id}     -> gửi lời mời; người kia đã mời mình trước thì thành bạn ngay
//	POST /v1/friends/answer {id, ok} -> nhận / từ chối lời mời đang nhận
//	POST /v1/friends/remove {id}     -> xoá bạn, rút lời mời đã gửi, hoặc bỏ lời mời đang nhận
//
// Mỗi tình bạn ghi 2 dòng trong bảng friends (a->b, b->a) nên liệt kê chỉ cần một câu truy vấn.
// Ai đang online / đang trong phòng thì MÁY NGƯỜI CHƠI tự biết từ danh sách sảnh của server phòng (tin "hall"),
// ở đây không giữ trạng thái online.
// Mỗi thay đổi báo cho người kia bằng pg_notify (server phòng đẩy xuống máy họ ngay): {"t":"friends","ev":...}.

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
)

const (
	maxFriends     = 200 // số bạn tối đa mỗi người
	maxFriendReqs  = 50  // số lời mời đang chờ tối đa (mỗi chiều)
	friendNameExpr = `COALESCE(NULLIF(a.nickname, ''), a.username)`
)

var (
	errFriendSelf = newErr(http.StatusBadRequest, "friend_self", "Không thể kết bạn với chính mình")
	errFriendMax  = newErr(http.StatusConflict, "friend_max", "Danh sách bạn bè đã đầy")
	errFriendNone = newErr(http.StatusNotFound, "friend_none", "Không tìm thấy người chơi này")
	errFriendDup  = newErr(http.StatusConflict, "friend_dup", "Hai người đã là bạn rồi")
	errNoRequest  = newErr(http.StatusNotFound, "no_request", "Không có lời mời kết bạn nào")
)

// displayName: biệt danh, chưa đặt thì lấy tên đăng nhập (giống chỗ hiện tên trong sảnh).
func displayName(a accountRow) string {
	if a.Nickname != nil && *a.Nickname != "" {
		return *a.Nickname
	}
	return a.Username
}

type friendRow struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// friendTarget kiểm id gửi lên và trả về tài khoản kia.
func (s *server) friendTarget(ctx context.Context, me int64, id int64) (accountRow, error) {
	if id == me || id <= 0 {
		return accountRow{}, errFriendSelf
	}
	o, err := s.accountByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return accountRow{}, errFriendNone
	}
	if err != nil {
		return accountRow{}, err
	}
	if o.Status != "active" {
		return accountRow{}, errFriendNone
	}
	return o, nil
}

// rowsOf chạy một câu truy vấn trả (id, name).
func rowsOf(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]friendRow, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []friendRow{}
	for rows.Next() {
		var f friendRow
		if err := rows.Scan(&f.ID, &f.Name); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *server) handleFriends(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var friends, incoming, outgoing []friendRow
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var e error
		if friends, e = rowsOf(ctx, tx, `SELECT f.friend_id, `+friendNameExpr+`
			FROM friends f JOIN accounts a ON a.id = f.friend_id
			WHERE f.account_id = $1 ORDER BY 2`, a.ID); e != nil {
			return e
		}
		if incoming, e = rowsOf(ctx, tx, `SELECT q.from_id, `+friendNameExpr+`
			FROM friend_requests q JOIN accounts a ON a.id = q.from_id
			WHERE q.to_id = $1 ORDER BY q.created_at`, a.ID); e != nil {
			return e
		}
		outgoing, e = rowsOf(ctx, tx, `SELECT q.to_id, `+friendNameExpr+`
			FROM friend_requests q JOIN accounts a ON a.id = q.to_id
			WHERE q.from_id = $1 ORDER BY q.created_at`, a.ID)
		return e
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"friends": friends, "incoming": incoming, "outgoing": outgoing})
}

// countFriends / countReqs: giới hạn để một người không nhồi bảng.
func countRow(ctx context.Context, tx pgx.Tx, sql string, args ...any) (int64, error) {
	var n int64
	err := tx.QueryRow(ctx, sql, args...).Scan(&n)
	return n, err
}

// makeFriends ghi 2 dòng bạn bè và xoá mọi lời mời giữa hai người.
func makeFriends(ctx context.Context, tx pgx.Tx, a, b int64) error {
	for _, id := range []int64{a, b} { // người GỬI lời mời cũng có thể đã đủ bạn trong lúc chờ
		if n, err := countRow(ctx, tx, `SELECT count(*) FROM friends WHERE account_id = $1`, id); err != nil {
			return err
		} else if n >= maxFriends {
			return errFriendMax
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO friends(account_id, friend_id) VALUES ($1,$2), ($2,$1)
		ON CONFLICT DO NOTHING`, a, b); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM friend_requests
		WHERE (from_id = $1 AND to_id = $2) OR (from_id = $2 AND to_id = $1)`, a, b)
	return err
}

func (s *server) handleFriendAdd(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req struct {
		ID int64 `json:"id"`
	}
	if err := readJSON(r, &req, 256); err != nil {
		return err
	}
	if !s.nagRL.allow(a.Username) {
		return errRateLimited
	}
	ctx := r.Context()
	o, err := s.friendTarget(ctx, a.ID, req.ID)
	if err != nil {
		return err
	}
	state := "requested"
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		state = "requested"
		n, err := countRow(ctx, tx, `SELECT count(*) FROM friends WHERE account_id = $1`, a.ID)
		if err != nil {
			return err
		}
		if n >= maxFriends {
			return errFriendMax
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT true FROM friends WHERE account_id=$1 AND friend_id=$2`,
			a.ID, o.ID).Scan(&exists); err == nil {
			return errFriendDup
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// người kia đã mời mình trước -> thành bạn luôn, không cần mời qua lại
		var back bool
		err = tx.QueryRow(ctx, `SELECT true FROM friend_requests WHERE from_id=$1 AND to_id=$2`, o.ID, a.ID).Scan(&back)
		if err == nil {
			state = "friends"
			if err := makeFriends(ctx, tx, a.ID, o.ID); err != nil {
				return err
			}
			return notify(ctx, tx, o.ID, map[string]any{"t": "friends", "ev": "ok", "id": a.ID, "name": displayName(a)})
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		m, err := countRow(ctx, tx, `SELECT count(*) FROM friend_requests WHERE from_id = $1`, a.ID)
		if err != nil {
			return err
		}
		if m >= maxFriendReqs {
			return errFriendMax
		}
		tag, err := tx.Exec(ctx, `INSERT INTO friend_requests(from_id, to_id) VALUES ($1,$2)
			ON CONFLICT DO NOTHING`, a.ID, o.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil // đã mời rồi: không báo lại trên máy người kia
		}
		return notify(ctx, tx, o.ID, map[string]any{"t": "friends", "ev": "req", "id": a.ID, "name": displayName(a)})
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"state": state, "id": o.ID, "name": displayName(o)})
}

func (s *server) handleFriendAnswer(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req struct {
		ID int64 `json:"id"`
		OK bool  `json:"ok"`
	}
	if err := readJSON(r, &req, 256); err != nil {
		return err
	}
	ctx := r.Context()
	o, err := s.friendTarget(ctx, a.ID, req.ID)
	if err != nil {
		return err
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var got bool
		err := tx.QueryRow(ctx, `DELETE FROM friend_requests WHERE from_id=$1 AND to_id=$2 RETURNING true`,
			o.ID, a.ID).Scan(&got)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoRequest
		}
		if err != nil {
			return err
		}
		if !req.OK {
			return notify(ctx, tx, o.ID, map[string]any{"t": "friends", "ev": "no", "id": a.ID, "name": displayName(a)})
		}
		if err := makeFriends(ctx, tx, a.ID, o.ID); err != nil {
			return err
		}
		return notify(ctx, tx, o.ID, map[string]any{"t": "friends", "ev": "ok", "id": a.ID, "name": displayName(a)})
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"ok": req.OK, "id": o.ID})
}

func (s *server) handleFriendRemove(w http.ResponseWriter, r *http.Request) error {
	a, err := s.economyAccount(r)
	if err != nil {
		return err
	}
	var req struct {
		ID int64 `json:"id"`
	}
	if err := readJSON(r, &req, 256); err != nil {
		return err
	}
	ctx := r.Context()
	if req.ID == a.ID || req.ID <= 0 {
		return errFriendSelf
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		if c, ok, err := readCouple(ctx, tx, a.ID); err != nil {
			return err
		} else if ok && c.partner == req.ID {
			return errCoupleBreak
		}
		if _, err := tx.Exec(ctx, `DELETE FROM friends
			WHERE (account_id=$1 AND friend_id=$2) OR (account_id=$2 AND friend_id=$1)`, a.ID, req.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM friend_requests
			WHERE (from_id=$1 AND to_id=$2) OR (from_id=$2 AND to_id=$1)`, a.ID, req.ID); err != nil {
			return err
		}
		return notify(ctx, tx, req.ID, map[string]any{"t": "friends", "ev": "gone", "id": a.ID, "name": displayName(a)})
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": req.ID})
}
