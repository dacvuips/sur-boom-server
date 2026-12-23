package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

// Hồ sơ người chơi (💧, Xu, Coin, cấp, đồ, túi...) — JSON của scripts/save_data.gd, lưu ở bảng profiles.
//   GET /v1/profile          -> {rev, data}
//   PUT /v1/profile {rev, data} -> {rev, data, clamped}   (409 rev_conflict: máy khác vừa lưu, kèm bản mới nhất)

const maxProfileBytes = 256 << 10

type profileResp struct {
	Rev     int64          `json:"rev"`
	Data    map[string]any `json:"data"`
	Clamped bool           `json:"clamped,omitempty"`
}

type profilePut struct {
	Rev  int64           `json:"rev"`
	Data json.RawMessage `json:"data"`
}

func (s *server) handleGetProfile(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	var p profileResp
	var raw []byte
	err = s.db.QueryRow(r.Context(), `SELECT rev, data FROM profiles WHERE account_id=$1`, a.ID).Scan(&p.Rev, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		p.Data = map[string]any{}
		return writeJSON(w, http.StatusOK, p)
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &p.Data); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, p)
}

func (s *server) handlePutProfile(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	if !s.saveRL.allow(a.Username) {
		return errRateLimited
	}
	var req profilePut
	if err := readJSON(r, &req, maxProfileBytes+1024); err != nil {
		return err
	}
	if len(req.Data) > maxProfileBytes {
		return newErr(http.StatusRequestEntityTooLarge, "profile_too_large", "Hồ sơ quá lớn")
	}
	var sent map[string]any
	if err := json.Unmarshal(req.Data, &sent); err != nil || sent == nil {
		return errBadRequest
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var rev int64
	var raw []byte
	var updated time.Time
	var bank guardBank
	// hai máy cùng lưu lần đầu: ON CONFLICT để máy sau chờ rồi nhận 409, không lỗi 500
	if _, err := tx.Exec(ctx, `INSERT INTO profiles(account_id) VALUES ($1) ON CONFLICT DO NOTHING`, a.ID); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT rev, data, updated_at, guard FROM profiles WHERE account_id=$1 FOR UPDATE`, a.ID).Scan(&rev, &raw, &updated, &bank); err != nil {
		return err
	}
	if bank.At == 0 { // hồ sơ mới, hoặc có từ trước khi có hạn mức
		bank = *newGuardBank(updated)
	}
	var old map[string]any
	if err := json.Unmarshal(raw, &old); err != nil {
		return err
	}
	if req.Rev != rev {
		tx.Rollback(ctx)
		return writeJSON(w, http.StatusConflict, map[string]any{"code": "rev_conflict",
			"message": "Hồ sơ vừa được lưu từ máy khác", "rev": rev, "data": old})
	}
	kept, vs := guardProfile(old, sent, &bank, time.Now(), s.isGM(a))
	out, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE profiles SET rev=rev+1, data=$2, guard=$3, updated_at=now() WHERE account_id=$1`, a.ID, out, bank); err != nil {
		return err
	}
	if len(vs) > 0 {
		detail, _ := json.Marshal(vs)
		if _, err := tx.Exec(ctx, `INSERT INTO profile_violations(account_id, detail, ip) VALUES ($1,$2,$3)`,
			a.ID, detail, clientIP(r, s.cfg.TrustProxy)); err != nil {
			return err
		}
		log.Printf("hồ sơ %s bị cắt: %s", a.Username, detail)
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, profileResp{Rev: rev + 1, Data: kept, Clamped: len(vs) > 0})
}
