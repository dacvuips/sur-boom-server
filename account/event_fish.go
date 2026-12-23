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

// Câu cá ở hồ phía nam sảnh (bom-godot/scripts/event/fish_window.gd):
//   POST /v1/event/fish/cast             thả câu: trừ 1 lượt, server hẹn lúc cá cắn (extra: bite, window — mili giây)
//   POST /v1/event/fish/pull             giật đúng lúc: server bốc loại + cỡ cá, cộng điểm tháng, phát 💧
//   POST /v1/event/fish/prize            nhận quà xếp hạng tháng trước
//   GET  /v1/event/fish/top              bảng tháng này: điểm (100 người) + cá to nhất (20)
// Điểm: tuế 1, chép 3, lươn 6, cá mập 15 (game gốc). Mỗi tháng một bảng mới (khoá month) nên không cần dọn đầu tháng.

type fishKind struct {
	ID    string    `json:"id"`
	W     int64     `json:"w"` // tỉ lệ (phần trăm)
	Pts   int64     `json:"pts"`
	Min   int64     `json:"min"` // cm
	Max   int64     `json:"max"`
	Coins eventGift `json:"rw"`
}

type fishPrize struct {
	To int64       `json:"to"` // tới hạng này
	Rw []eventGift `json:"rw"`
}

type fishConf struct {
	Fish struct {
		Casts  int64       `json:"casts"` // lượt mỗi ngày
		Wait   [2]int64    `json:"wait"`  // cá cắn sau (mili giây)
		Window int64       `json:"window"`
		MinPts int64       `json:"min_pts"` // điểm tối thiểu để nhận quà tháng
		Kinds  []fishKind  `json:"kinds"`
		Prizes []fishPrize `json:"prizes"`
	} `json:"fish"`
}

const (
	fishLag     = 1500 // nới cho đường truyền chậm (mili giây): giật tới server muộn hơn ở máy
	fishTopSize = 100
	fishBigSize = 20
)

var (
	errFishDone = newErr(http.StatusConflict, "fish_done", "Hôm nay đã hết lượt câu")
	errFishGone = newErr(http.StatusConflict, "fish_gone", "Cá đã chạy mất")
)

func (c *fishConf) check(gifts func(where string, g []eventGift) error) error {
	f := c.Fish
	if f.Casts < 1 || f.Wait[0] < 500 || f.Wait[1] <= f.Wait[0] || f.Window < 300 || len(f.Kinds) == 0 || len(f.Prizes) == 0 {
		return errors.New("fish: thiếu mốc")
	}
	sum := int64(0)
	for _, k := range f.Kinds {
		if k.ID == "" || k.W < 1 || k.Pts < 1 || k.Min < 1 || k.Max <= k.Min {
			return fmt.Errorf("fish %q sai", k.ID)
		}
		sum += k.W
		if err := gifts("fish "+k.ID, []eventGift{k.Coins}); err != nil {
			return err
		}
	}
	if sum != 100 {
		return fmt.Errorf("fish: tổng tỉ lệ %d, phải là 100", sum)
	}
	for i, p := range f.Prizes {
		if p.To < 1 || p.To > fishTopSize || (i > 0 && p.To <= f.Prizes[i-1].To) {
			return errors.New("fish: hạng nhận quà phải tăng dần, tối đa 100")
		}
		if err := gifts(fmt.Sprintf("fish hạng %d", p.To), p.Rw); err != nil {
			return err
		}
	}
	return nil
}

type fishState struct {
	Day   string `json:"day"`
	Used  int64  `json:"used"`
	At    int64  `json:"at"`    // lúc thả câu (mili giây unix); 0 = không có câu nào đang thả
	Bite  int64  `json:"bite"`  // cá cắn sau chừng này
	Prize string `json:"prize"` // tháng gần nhất đã nhận quà xếp hạng
}

func (f fishState) view(day string) fishState {
	if f.Day != day {
		f.Day, f.Used = day, 0
	}
	return f
}

func fishMonth(t time.Time) string { return t.In(vnZone).Format("2006-01") }

func lastMonth(t time.Time) string {
	v := t.In(vnZone)
	return time.Date(v.Year(), v.Month(), 0, 12, 0, 0, 0, vnZone).Format("2006-01")
}

func claimCast(ctx context.Context, tx pgx.Tx, p *gameProfile, _ eventReq, now time.Time) (claimed, error) {
	var f fishState
	if err := lockEvent(ctx, tx, p.accountID, "fish", &f); err != nil {
		return claimed{}, err
	}
	f = f.view(eventDay(now))
	c := eventCfg.Fish
	if f.Used >= c.Casts {
		return claimed{}, errFishDone
	}
	n, err := randIndex(int(c.Wait[1] - c.Wait[0]))
	if err != nil {
		return claimed{}, err
	}
	f.Used++
	f.At, f.Bite = now.UnixMilli(), c.Wait[0]+int64(n)
	return claimed{extra: map[string]any{"bite": f.Bite, "window": c.Window}}, saveEvent(ctx, tx, p.accountID, "fish", f)
}

func claimPull(ctx context.Context, tx pgx.Tx, p *gameProfile, _ eventReq, now time.Time) (claimed, error) {
	var f fishState
	if err := lockEvent(ctx, tx, p.accountID, "fish", &f); err != nil {
		return claimed{}, err
	}
	c := eventCfg.Fish
	t := now.UnixMilli() - f.At
	if f.At == 0 || t < f.Bite || t > f.Bite+c.Window+fishLag {
		return claimed{}, errFishGone
	}
	f.At = 0 // mỗi lần thả chỉ giật được một con
	r, err := randIndex(100)
	if err != nil {
		return claimed{}, err
	}
	k := c.Kinds[0]
	for _, x := range c.Kinds {
		if k = x; int64(r) < x.W {
			break
		}
		r -= int(x.W)
	}
	n, err := randIndex(int(k.Max - k.Min + 1))
	if err != nil {
		return claimed{}, err
	}
	cm := k.Min + int64(n)
	var best int64
	if err := tx.QueryRow(ctx, `INSERT INTO fish_month AS m (month, account_id, points, fish, best_kind, best_cm, updated_at) VALUES ($1,$2,$3,1,$4,$5,$6)
		ON CONFLICT (month, account_id) DO UPDATE SET points = m.points + $3, fish = m.fish + 1, updated_at = $6,
			best_kind = CASE WHEN $5 > m.best_cm THEN $4 ELSE m.best_kind END, best_cm = GREATEST(m.best_cm, $5)
		RETURNING best_cm`, fishMonth(now), p.accountID, k.Pts, k.ID, cm, now).Scan(&best); err != nil {
		return claimed{}, err
	}
	return claimed{gifts: []eventGift{k.Coins}, extra: map[string]any{"kind": k.ID, "cm": cm, "pts": k.Pts, "best": best == cm}},
		saveEvent(ctx, tx, p.accountID, "fish", f)
}

// fishRank: hạng + điểm của một người trong tháng (0 = chưa câu được con nào).
func fishRank(ctx context.Context, tx pgx.Tx, id int64, month string) (rank, pts int64, err error) {
	err = tx.QueryRow(ctx, `SELECT m.points, 1 + (SELECT count(*) FROM fish_month o WHERE o.month = m.month
			AND (o.points, m.updated_at, m.account_id) > (m.points, o.updated_at, o.account_id))
		FROM fish_month m WHERE m.month = $1 AND m.account_id = $2`, month, id).Scan(&pts, &rank)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	return rank, pts, err
}

// fishPrizeOf: quà tháng trước còn chờ nhận (nil = không có).
func fishPrizeOf(ctx context.Context, tx pgx.Tx, id int64, f fishState, now time.Time) (int64, []eventGift, error) {
	month := lastMonth(now)
	if f.Prize == month {
		return 0, nil, nil
	}
	rank, pts, err := fishRank(ctx, tx, id, month)
	if err != nil || rank == 0 || pts < eventCfg.Fish.MinPts {
		return 0, nil, err
	}
	for _, p := range eventCfg.Fish.Prizes {
		if rank <= p.To {
			return rank, p.Rw, nil
		}
	}
	return 0, nil, nil
}

func claimFishPrize(ctx context.Context, tx pgx.Tx, p *gameProfile, _ eventReq, now time.Time) (claimed, error) {
	var f fishState
	if err := lockEvent(ctx, tx, p.accountID, "fish", &f); err != nil {
		return claimed{}, err
	}
	_, rw, err := fishPrizeOf(ctx, tx, p.accountID, f, now)
	if err != nil {
		return claimed{}, err
	}
	if rw == nil {
		return claimed{}, errEventClaimed
	}
	f.Prize = lastMonth(now)
	return claimed{gifts: slices.Clone(rw)}, saveEvent(ctx, tx, p.accountID, "fish", f)
}

func fishInfo(ctx context.Context, tx pgx.Tx, id int64, f fishState, now time.Time) (map[string]any, error) {
	rank, pts, err := fishRank(ctx, tx, id, fishMonth(now))
	if err != nil {
		return nil, err
	}
	pr, rw, err := fishPrizeOf(ctx, tx, id, f, now)
	if err != nil {
		return nil, err
	}
	c := eventCfg.Fish
	out := map[string]any{"left": c.Casts - f.view(eventDay(now)).Used, "casts": c.Casts, "rank": rank, "pts": pts,
		"month": fishMonth(now), "kinds": c.Kinds, "prizes": c.Prizes, "min_pts": c.MinPts, "prize": nil}
	if rw != nil {
		out["prize"] = map[string]any{"rank": pr, "rw": rw}
	}
	return out, nil
}

func (s *server) handleFishTop(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.requireAccount(r); err != nil {
		return err
	}
	ctx, month := r.Context(), fishMonth(eventNow())
	top, big := []map[string]any{}, []map[string]any{}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		read := func(order string, n int, out *[]map[string]any) error {
			rows, err := tx.Query(ctx, `SELECT m.account_id, `+friendNameExpr+`, m.points, m.best_kind, m.best_cm
				FROM fish_month m JOIN accounts a ON a.id = m.account_id WHERE m.month = $1 ORDER BY `+order+` LIMIT $2`, month, n)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id, pts, cm int64
				var name, kind string
				if err := rows.Scan(&id, &name, &pts, &kind, &cm); err != nil {
					return err
				}
				*out = append(*out, map[string]any{"id": id, "name": name, "pts": pts, "kind": kind, "cm": cm})
			}
			return rows.Err()
		}
		top, big = top[:0], big[:0]
		if err := read(`m.points DESC, m.updated_at, m.account_id`, fishTopSize, &top); err != nil {
			return err
		}
		return read(`m.best_cm DESC, m.updated_at, m.account_id`, fishBigSize, &big)
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"month": month, "top": top, "big": big})
}
