package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Event ở sảnh: khung chung + Điểm danh (daily) và Nhiệm vụ (quest); các event khác ở event_games.go, event_luck.go, mùa lễ ở event_season.go. Kế hoạch: bom-godot/docs/EVENT_PLAN.md.
//   GET  /v1/event/info                        trạng thái mọi event (kèm bảng quà để game vẽ)
//   POST /v1/event/daily/claim                 nhận ô điểm danh hôm nay
//   POST /v1/event/quest/claim {chain|today}   nhận quà bậc hiện tại của một chuỗi / một nhiệm vụ ngày
//     -> {info, reward:[...], rev, data}       (rev, data = hồ sơ mới, như Siêu Thị)
//   POST /internal/event/online {ids}                               server phòng báo mỗi 60 giây ai đang online
//   POST /internal/event/match {mid, mode, sec, players:[{id, win, kills, boxes, rescues}]}   trận / vòng vừa xong
// Bảng quà, mốc: events.json. Phút online và kết quả trận chỉ đến từ server phòng; máy người chơi không tự khai được.

//go:embed events.json
var eventsJSON []byte

// eventGift: một phần quà trong events.json. Chỉ dùng một trong các loại coins / exp / item / boost / wear.
type eventGift struct {
	Coins int64  `json:"coins,omitempty"` // 💧
	Exp   int64  `json:"exp,omitempty"`
	Item  string `json:"item,omitempty"`  // mã túi
	Boost string `json:"boost,omitempty"` // exp | coins: +50% trong N giờ
	N     int64  `json:"n,omitempty"`
	Wear  int64  `json:"wear,omitempty"`  // 1 món đồ mặc ngẫu nhiên chưa có (eventConf.Wear)
	Own   string `json:"own,omitempty"`   // đúng một món Siêu Thị (đã có: đổi ra 💧)
	Chest int64  `json:"chest,omitempty"` // Đảo kho báu: chỉ dùng trong ô bàn cờ
	Dice  int64  `json:"dice,omitempty"`
}

type eventStep struct {
	ID   string      `json:"id,omitempty"` // nhiệm vụ ngày
	Kind string      `json:"kind"`         // play | win | kill | box | rescue | online (giây, chỉ nhiệm vụ ngày)
	Mode string      `json:"mode,omitempty"`
	Need int64       `json:"need"`
	Rw   []eventGift `json:"rw"`
}

type eventChain struct {
	ID    string      `json:"id"` // classic | boss | world
	Steps []eventStep `json:"steps"`
}

type eventConf struct {
	Daily struct {
		NeedSec int64         `json:"need_sec"`
		Cells   [][]eventGift `json:"cells"`
	} `json:"daily"`
	Wear struct {
		Slots    []string `json:"slots"`
		MaxPrice int64    `json:"max_price"`
		Coins    int64    `json:"coins"` // đã có hết: đổi ra 💧
	} `json:"wear"`
	Quest struct {
		MinSec     int64        `json:"min_sec"`     // trận ngắn hơn không tính
		MaxMatches int64        `json:"max_matches"` // số trận tính nhiệm vụ mỗi ngày
		Chains     []eventChain `json:"chains"`
		Today      []eventStep  `json:"today"`
	} `json:"quest"`
	gamesConf   // event_games.go
	luckConf    // event_luck.go
	seasonsConf // event_season.go
	fishConf    // event_fish.go
	coupleConf  // couple.go
	wear        []catItem
}

var eventCfg = mustEvents(eventsJSON)

func mustEvents(b []byte) *eventConf {
	c, err := parseEvents(b)
	if err != nil {
		panic(fmt.Sprintf("events.json: %v", err))
	}
	return c
}

func parseEvents(b []byte) (*eventConf, error) {
	c := &eventConf{}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, err
	}
	if len(c.Daily.Cells) == 0 || c.Daily.NeedSec <= 0 {
		return nil, errors.New("thiếu daily")
	}
	check := func(where string, gifts []eventGift) error {
		if len(gifts) == 0 {
			return fmt.Errorf("%s: không có quà", where)
		}
		for _, g := range gifts {
			switch {
			case g.Item != "":
				if _, ok := shopCatalog.byStock[g.Item]; !ok || g.N < 1 {
					return fmt.Errorf("%s: vật phẩm sai %q x%d", where, g.Item, g.N)
				}
			case g.Boost != "":
				if (g.Boost != "exp" && g.Boost != "coins") || g.N < 1 {
					return fmt.Errorf("%s: thẻ tăng sai", where)
				}
			case g.Own != "":
				if _, ok := shopCatalog.goods("own", g.Own); !ok {
					return fmt.Errorf("%s: không có món %q", where, g.Own)
				}
			case (g.Chest > 0 || g.Dice > 0) && strings.HasPrefix(where, "marble ô"):
			case g.Coins <= 0 && g.Exp <= 0 && g.Wear != 1:
				return fmt.Errorf("%s: quà rỗng", where)
			}
		}
		return nil
	}
	for i, cell := range c.Daily.Cells {
		if err := check(fmt.Sprintf("ô %d", i+1), cell); err != nil {
			return nil, err
		}
	}
	kinds := []string{"play", "win", "kill", "box", "rescue"}
	for _, ch := range c.Quest.Chains {
		for i, s := range ch.Steps {
			where := fmt.Sprintf("%s bậc %d", ch.ID, i+1)
			if !slices.Contains(kinds, s.Kind) || s.Need < 1 {
				return nil, fmt.Errorf("%s: nhiệm vụ sai", where)
			}
			if err := check(where, s.Rw); err != nil {
				return nil, err
			}
		}
	}
	for _, s := range c.Quest.Today {
		if s.ID == "" || s.Need < 1 || (s.Kind != "online" && !slices.Contains(kinds, s.Kind)) {
			return nil, fmt.Errorf("nhiệm vụ ngày %q sai", s.ID)
		}
		if err := check(s.ID, s.Rw); err != nil {
			return nil, err
		}
	}
	if err := c.gamesConf.check(check, kinds); err != nil {
		return nil, err
	}
	if err := c.luckConf.check(check); err != nil {
		return nil, err
	}
	if err := c.seasonsConf.check(check); err != nil {
		return nil, err
	}
	if err := c.fishConf.check(check); err != nil {
		return nil, err
	}
	if err := c.coupleConf.check(check); err != nil {
		return nil, err
	}
	for _, it := range shopCatalog.items {
		if !it.stock() && it.Price > 0 && it.Price <= c.Wear.MaxPrice && slices.Contains(c.Wear.Slots, it.Slot) {
			c.wear = append(c.wear, it)
		}
	}
	if len(c.wear) == 0 {
		return nil, errors.New("wear: không có món nào")
	}
	sort.Slice(c.wear, func(i, j int) bool { return c.wear[i].ID < c.wear[j].ID })
	return c, nil
}

var (
	errEventEarly   = newErr(http.StatusConflict, "event_early", "Chưa đủ điều kiện nhận quà")
	errEventClaimed = newErr(http.StatusConflict, "event_claimed", "Đã nhận quà rồi")
)

// ---------------------------------------------------------------- ngày + trạng thái

var vnZone = time.FixedZone("ICT", 7*3600) // ngày mới lúc 0h giờ Việt Nam (container chạy UTC)

var eventNow = time.Now // test thay để qua ngày

func eventDay(t time.Time) string { return t.In(vnZone).Format("2006-01-02") }

type dailyState struct {
	N    int    `json:"n"`    // số ô đã nhận trong vòng này
	Last string `json:"last"` // ngày nhận gần nhất
}

type chainState struct {
	Step int   `json:"step"` // bậc đang làm (= số bậc đã nhận quà)
	N    int64 `json:"n"`    // tiến độ bậc này, đếm từ lúc mở bậc
}

type questState struct {
	Chains map[string]chainState `json:"chains"`
	Day    string                `json:"day"`
	Today  []string              `json:"today"` // nhiệm vụ ngày đã nhận quà
}

type boostState struct {
	Exp   int64 `json:"exp"` // hết hạn (giây unix)
	Coins int64 `json:"coins"`
}

type dayStats struct {
	Online, Matches, Wins, Kills, Boxes, Rescues int64
}

func (d dayStats) of(kind string) int64 {
	switch kind {
	case "online":
		return d.Online
	case "play":
		return d.Matches
	case "win":
		return d.Wins
	case "kill":
		return d.Kills
	case "box":
		return d.Boxes
	case "rescue":
		return d.Rescues
	}
	return 0
}

// lockEvent đọc + khoá trạng thái một event (chưa có thì tạo). Mọi nơi SỬA trạng thái phải qua đây.
func lockEvent(ctx context.Context, tx pgx.Tx, id int64, event string, out any) error {
	if _, err := tx.Exec(ctx, `INSERT INTO event_state(account_id, event) VALUES ($1,$2) ON CONFLICT DO NOTHING`, id, event); err != nil {
		return err
	}
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT data FROM event_state WHERE account_id=$1 AND event=$2 FOR UPDATE`, id, event).Scan(&raw); err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func saveEvent(ctx context.Context, tx pgx.Tx, id int64, event string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE event_state SET data=$3, updated_at=now() WHERE account_id=$1 AND event=$2`, id, event, b)
	return err
}

func readDay(ctx context.Context, tx pgx.Tx, id int64, day string) (dayStats, error) {
	var d dayStats
	err := tx.QueryRow(ctx, `SELECT online_sec, matches, wins, kills, boxes, rescues FROM event_daily WHERE account_id=$1 AND day=$2::text::date`,
		id, day).Scan(&d.Online, &d.Matches, &d.Wins, &d.Kills, &d.Boxes, &d.Rescues)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return d, err
}

// ---------------------------------------------------------------- phát quà

func randIndex(n int) (int, error) {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0, err
	}
	return int(v.Int64()), nil
}

// addExp cộng EXP và lên cấp như SaveData.apply_rewards (cấp N cần N × 100, tối đa 720).
func (p *gameProfile) addExp(n int64) {
	exp, lv := p.num("exp")+n, p.num("level")
	for lv < int64(counterRules["level"].max) && exp >= lv*100 {
		exp -= lv * 100
		lv++
	}
	p.setNum("exp", exp)
	p.setNum("level", lv)
}

// grant phát quà vào hồ sơ đang khoá (chưa save), ghi sổ, trả danh sách quà thật để game hiện.
func grant(ctx context.Context, tx pgx.Tx, p *gameProfile, gifts []eventGift, mult int64, kind string, now time.Time) ([]map[string]any, error) {
	out := []map[string]any{}
	coins := func(n int64) error {
		p.setNum("coins", p.num("coins")+n)
		out = append(out, map[string]any{"k": "coins", "n": n})
		return writeLedger(ctx, tx, p.accountID, ledgerRow{Kind: kind, DCoins: n})
	}
	for _, g := range gifts {
		var err error
		switch {
		case g.Coins > 0:
			err = coins(g.Coins * mult)
		case g.Exp > 0:
			p.addExp(g.Exp * mult)
			out = append(out, map[string]any{"k": "exp", "n": g.Exp * mult})
			err = writeLedger(ctx, tx, p.accountID, ledgerRow{Kind: kind, Item: "exp", Qty: g.Exp * mult})
		case g.Item != "":
			n := g.N * mult
			p.addStock(g.Item, n)
			out = append(out, map[string]any{"k": "item", "id": g.Item, "n": n})
			err = writeLedger(ctx, tx, p.accountID, ledgerRow{Kind: kind, Item: g.Item, Qty: n})
		case g.Boost != "":
			var b boostState
			if err = lockEvent(ctx, tx, p.accountID, "boost", &b); err != nil {
				return nil, err
			}
			until := &b.Exp
			if g.Boost == "coins" {
				until = &b.Coins
			}
			h := g.N * mult
			*until = max(*until, now.Unix()) + h*3600 // còn hạn: cộng dồn
			out = append(out, map[string]any{"k": "boost", "id": g.Boost, "n": h})
			if err = saveEvent(ctx, tx, p.accountID, "boost", b); err == nil {
				err = writeLedger(ctx, tx, p.accountID, ledgerRow{Kind: kind, Item: "boost_" + g.Boost, Qty: h})
			}
		case g.Wear > 0 || g.Own != "": // luôn 1 món
			src := eventCfg.wear
			if g.Own != "" {
				it, _ := shopCatalog.item(g.Own)
				src = []catItem{it}
			}
			var pool []catItem
			have := map[string]bool{}
			for _, id := range p.owned() {
				have[id] = true
			}
			for _, it := range src {
				if !have[it.ID] {
					pool = append(pool, it)
				}
			}
			if len(pool) == 0 {
				err = coins(eventCfg.Wear.Coins)
				break
			}
			var i int
			if i, err = randIndex(len(pool)); err != nil {
				return nil, err
			}
			p.giveOwned(pool[i], false)
			out = append(out, map[string]any{"k": "own", "id": pool[i].ID, "n": 1})
			err = writeLedger(ctx, tx, p.accountID, ledgerRow{Kind: kind, Item: pool[i].ID, Qty: 1})
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---------------------------------------------------------------- API cho máy người chơi

// dailyView: vòng đã đủ ô và sang ngày mới thì vòng mới bắt đầu từ ô 1.
func dailyView(d dailyState, day string) dailyState {
	if d.N >= len(eventCfg.Daily.Cells) && d.Last != day {
		d.N = 0
	}
	return d
}

func questView(q questState, day string) questState {
	if q.Chains == nil {
		q.Chains = map[string]chainState{}
	}
	if q.Day != day {
		q.Day, q.Today = day, nil
	}
	return q
}

func eventInfo(ctx context.Context, tx pgx.Tx, id int64, now time.Time) (map[string]any, error) {
	day := eventDay(now)
	st, err := readDay(ctx, tx, id, day)
	if err != nil {
		return nil, err
	}
	var d dailyState
	var q questState
	var b boostState
	var g gamesState
	var sv seasonState
	var fs fishState
	rows, err := tx.Query(ctx, `SELECT event, data FROM event_state WHERE account_id=$1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ev string
		var raw []byte
		if err := rows.Scan(&ev, &raw); err != nil {
			return nil, err
		}
		dst := map[string]any{"daily": &d, "quest": &q, "boost": &b, "season": &sv, "fish": &fs,
			"care": &g.care, "plant": &g.plant, "marble": &g.marble, "fruit": &g.fruit, "egg": &g.egg, "card": &g.card}[ev]
		if dst != nil {
			if err := json.Unmarshal(raw, dst); err != nil {
				return nil, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	d, q = dailyView(d, day), questView(q, day)
	sunday := now.In(vnZone).Weekday() == time.Sunday
	chains := []map[string]any{}
	for _, ch := range eventCfg.Quest.Chains {
		cs := q.Chains[ch.ID]
		chains = append(chains, map[string]any{"id": ch.ID, "step": cs.Step, "n": cs.N, "steps": ch.Steps})
	}
	today := []map[string]any{}
	for _, s := range eventCfg.Quest.Today {
		today = append(today, map[string]any{"id": s.ID, "kind": s.Kind, "need": s.Need, "rw": s.Rw,
			"n": min(st.of(s.Kind), s.Need), "done": slices.Contains(q.Today, s.ID)})
	}
	games, err := gamesInfo(ctx, tx, id, g, st, now)
	if err != nil {
		return nil, err
	}
	fish, err := fishInfo(ctx, tx, id, fs, now)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"fish": fish, "games": games, "season": seasonInfo(sv, now),
		"now": now.Unix(), "day": day, "online": st.Online, "boost": b,
		"daily": map[string]any{"n": d.N, "done": d.Last == day, "need": eventCfg.Daily.NeedSec, "x2": sunday, "cells": eventCfg.Daily.Cells},
		"quest": map[string]any{"chains": chains, "today": today, "matches": st.Matches, "max_matches": eventCfg.Quest.MaxMatches},
	}, nil
}

func (s *server) handleEventInfo(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	var info map[string]any
	if err := s.inTx(r.Context(), func(tx pgx.Tx) error {
		now := eventNow()
		if err := marbleLogin(r.Context(), tx, a.ID, eventDay(now)); err != nil {
			return err
		}
		var err error
		info, err = eventInfo(r.Context(), tx, a.ID, now)
		return err
	}); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, info)
}

type eventReq struct {
	Chain string `json:"chain"`
	Today string `json:"today"`
	Tree  string `json:"tree"`
	Slot  int    `json:"slot"`
	ID    int64  `json:"id"` // cặp đôi (couple.go)
	OK    bool   `json:"ok"`
	Ring  string `json:"ring"`
}

// claimed: kết quả một lệnh event.
type claimed struct {
	gifts []eventGift      // phát vào hồ sơ
	mult  int64            // nhân quà (0 = 1)
	shown []map[string]any // phần đã cộng vào trạng thái event (hòm báu, xúc xắc): chỉ để game hiện
	extra map[string]any   // trả thêm cho game (kết quả xúc xắc)
}

// eventClaim: kiểm điều kiện + ghi "đã nhận", trả quà cần phát. Chạy khi hồ sơ người chơi đang khoá,
// nên bấm nhiều lần cùng lúc thì các lần sau thấy đã nhận.
type eventClaim func(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, now time.Time) (claimed, error)

func (s *server) eventAct(kind string, claim eventClaim) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		a, err := s.economyAccount(r)
		if err != nil {
			return err
		}
		var req eventReq
		if err := readJSON(r, &req, 1024); err != nil {
			return err
		}
		ctx, now := r.Context(), eventNow()
		var p *gameProfile
		var got []map[string]any
		var info map[string]any
		var c claimed
		if err := s.inTx(ctx, func(tx pgx.Tx) error {
			var err error
			if p, err = lockProfile(ctx, tx, a.ID); err != nil {
				return err
			}
			if c, err = claim(ctx, tx, p, req, now); err != nil {
				return err
			}
			if got, err = grant(ctx, tx, p, c.gifts, max(1, c.mult), kind, now); err != nil {
				return err
			}
			if err = p.save(ctx, tx); err != nil {
				return err
			}
			if info, err = eventInfo(ctx, tx, a.ID, now); err != nil {
				return err
			}
			return notify(ctx, tx, a.ID, p.walletMsg())
		}); err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, map[string]any{"info": info, "reward": append(c.shown, got...), "extra": c.extra, "rev": p.rev, "data": p.data})
	}
}

func claimDaily(ctx context.Context, tx pgx.Tx, p *gameProfile, _ eventReq, now time.Time) (claimed, error) {
	id := p.accountID
	day := eventDay(now)
	var d dailyState
	if err := lockEvent(ctx, tx, id, "daily", &d); err != nil {
		return claimed{}, err
	}
	if d.Last == day {
		return claimed{}, errEventClaimed
	}
	st, err := readDay(ctx, tx, id, day)
	if err != nil {
		return claimed{}, err
	}
	if st.Online < eventCfg.Daily.NeedSec {
		return claimed{}, errEventEarly
	}
	d = dailyView(d, day)
	gifts := eventCfg.Daily.Cells[d.N]
	d.N, d.Last = d.N+1, day
	mult := int64(1)
	if now.In(vnZone).Weekday() == time.Sunday {
		mult = 2
	}
	return claimed{gifts: gifts, mult: mult}, saveEvent(ctx, tx, id, "daily", d)
}

func claimQuest(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, now time.Time) (claimed, error) {
	id := p.accountID
	day := eventDay(now)
	var q questState
	if err := lockEvent(ctx, tx, id, "quest", &q); err != nil {
		return claimed{}, err
	}
	q = questView(q, day)
	if req.Today != "" {
		for _, s := range eventCfg.Quest.Today {
			if s.ID != req.Today {
				continue
			}
			if slices.Contains(q.Today, s.ID) {
				return claimed{}, errEventClaimed
			}
			st, err := readDay(ctx, tx, id, day)
			if err != nil {
				return claimed{}, err
			}
			if st.of(s.Kind) < s.Need {
				return claimed{}, errEventEarly
			}
			q.Today = append(q.Today, s.ID)
			return claimed{gifts: s.Rw}, saveEvent(ctx, tx, id, "quest", q)
		}
		return claimed{}, errBadRequest
	}
	for _, ch := range eventCfg.Quest.Chains {
		if ch.ID != req.Chain {
			continue
		}
		cs := q.Chains[ch.ID]
		if cs.Step >= len(ch.Steps) {
			return claimed{}, errEventClaimed
		}
		step := ch.Steps[cs.Step]
		if cs.N < step.Need {
			return claimed{}, errEventEarly
		}
		q.Chains[ch.ID] = chainState{Step: cs.Step + 1}
		return claimed{gifts: step.Rw}, saveEvent(ctx, tx, id, "quest", q)
	}
	return claimed{}, errBadRequest
}

// ---------------------------------------------------------------- nội bộ (server phòng)

const (
	pingGap = 150 // giây: hai lần báo cách xa hơn thì coi là vừa vào lại, không cộng khoảng trống
	pingMax = 75  // giây tối đa cộng cho một lần báo (server phòng báo mỗi 60 giây)
)

// eventOnline cộng phút online trong ngày; báo cho người vừa đủ phút điểm danh.
func (s *server) eventOnline(ctx context.Context, ids []int64, now time.Time) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `INSERT INTO event_daily AS d (account_id, day, last_ping)
			SELECT id, $2::text::date, $3 FROM accounts WHERE id = ANY($1) ORDER BY id
			ON CONFLICT (account_id, day) DO UPDATE SET
				online_sec = d.online_sec + CASE WHEN EXCLUDED.last_ping - d.last_ping BETWEEN interval '0' AND make_interval(secs => $4)
					THEN LEAST($5, round(extract(epoch FROM EXCLUDED.last_ping - d.last_ping))::int) ELSE 0 END,
				last_ping = GREATEST(d.last_ping, EXCLUDED.last_ping)
			RETURNING account_id, online_sec`, ids, eventDay(now), now, float64(pingGap), pingMax)
		if err != nil {
			return err
		}
		marks := []int64{eventCfg.Daily.NeedSec}
		if v, _ := eventCfg.seasonsConf.at(now); v != nil {
			marks = append(marks, v.NeedSec)
		}
		for _, q := range eventCfg.Quest.Today {
			if q.Kind == "online" {
				marks = append(marks, q.Need)
			}
		}
		var ready []int64
		for rows.Next() {
			var id, sec int64
			if err := rows.Scan(&id, &sec); err != nil {
				rows.Close()
				return err
			}
			if sec > pingMax && sec%600 < pingMax { // mỗi 10 phút: có cơm / quả mới
				ready = append(ready, id)
				continue
			}
			for _, need := range marks {
				if sec >= need && sec < need+pingMax {
					ready = append(ready, id)
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		return notifyMany(ctx, tx, ready, map[string]any{"t": "event"})
	})
}

type eventPlayer struct {
	ID      int64 `json:"id"`
	Win     bool  `json:"win"`
	Kills   int64 `json:"kills"`
	Boxes   int64 `json:"boxes"`
	Rescues int64 `json:"rescues"`
}

func (p eventPlayer) of(kind string) int64 {
	switch kind {
	case "play":
		return 1
	case "win":
		if p.Win {
			return 1
		}
	case "kill":
		return p.Kills
	case "box":
		return p.Boxes
	case "rescue":
		return p.Rescues
	}
	return 0
}

// chainHas: trận ở chế độ mode có tính cho chuỗi không. Đại Chiến mang tiền tố "w:" (rooms/event.go).
func chainHas(chain, mode string) bool {
	world := strings.HasPrefix(mode, "w:")
	switch chain {
	case "classic":
		return !world
	case "boss":
		return mode == "boss_hunt" || mode == "w:boss"
	case "world":
		return world
	}
	return false
}

func clampStat(v, hi int64) int64 { return max(0, min(v, hi)) }

// eventMatch: một trận / vòng xong -> số liệu ngày + tiến độ các chuỗi. Cùng mid chỉ tính một lần.
func (s *server) eventMatch(ctx context.Context, mid, mode string, sec int64, players []eventPlayer, now time.Time) error {
	if len(mid) < 3 || len(mid) > 96 || len(mode) > 32 || len(players) > 128 {
		return errBadRequest
	}
	if sec < eventCfg.Quest.MinSec || len(players) == 0 {
		return nil
	}
	day := eventDay(now)
	ps := slices.Clone(players)
	sort.Slice(ps, func(i, j int) bool { return ps[i].ID < ps[j].ID }) // khoá theo thứ tự id: hai trận xong cùng lúc không khoá chéo
	return s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO event_match_log(mid) VALUES ($1) ON CONFLICT DO NOTHING`, mid)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM event_match_log WHERE created_at < now() - interval '7 days'`); err != nil {
			return err
		}
		var told []int64
		for _, p := range ps {
			p.Kills, p.Boxes, p.Rescues = clampStat(p.Kills, 500), clampStat(p.Boxes, 2000), clampStat(p.Rescues, 200)
			win := p.of("win")
			var nth int64 // trận thứ mấy trong ngày
			err := tx.QueryRow(ctx, `INSERT INTO event_daily AS d (account_id, day, matches, wins, kills, boxes, rescues)
				SELECT id, $2::text::date, 1, $3, $4, $5, $6 FROM accounts WHERE id = $1
				ON CONFLICT (account_id, day) DO UPDATE SET matches = d.matches + 1, wins = d.wins + EXCLUDED.wins,
					kills = d.kills + EXCLUDED.kills, boxes = d.boxes + EXCLUDED.boxes, rescues = d.rescues + EXCLUDED.rescues
				WHERE d.matches < $7 RETURNING matches`, p.ID, day, win, p.Kills, p.Boxes, p.Rescues, eventCfg.Quest.MaxMatches).Scan(&nth)
			if errors.Is(err, pgx.ErrNoRows) {
				continue // không có tài khoản, hoặc đã đủ số trận tính trong ngày
			}
			if err != nil {
				return err
			}
			var q questState
			if err := lockEvent(ctx, tx, p.ID, "quest", &q); err != nil {
				return err
			}
			q = questView(q, day)
			for _, ch := range eventCfg.Quest.Chains {
				cs := q.Chains[ch.ID]
				if cs.Step >= len(ch.Steps) || !chainHas(ch.ID, mode) {
					continue
				}
				step := ch.Steps[cs.Step]
				if step.Mode != "" && step.Mode != mode {
					continue
				}
				cs.N = min(step.Need, cs.N+p.of(step.Kind))
				q.Chains[ch.ID] = cs
			}
			if err := saveEvent(ctx, tx, p.ID, "quest", q); err != nil {
				return err
			}
			if nth%eventCfg.Marble.PerMatch == 0 { // đủ số trận: thêm 1 xúc xắc
				if err := marbleAdd(ctx, tx, p.ID, day, 1); err != nil {
					return err
				}
			}
			if p.Win {
				if err := cardWin(ctx, tx, p.ID, day); err != nil {
					return err
				}
			}
			told = append(told, p.ID)
		}
		return notifyMany(ctx, tx, told, map[string]any{"t": "event"})
	})
}

func (s *server) handleInternalEventOnline(w http.ResponseWriter, r *http.Request) error {
	if err := s.internalOK(r); err != nil {
		return err
	}
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if err := readJSON(r, &req, 32<<10); err != nil {
		return err
	}
	if len(req.IDs) > 1000 {
		return errBadRequest
	}
	if len(req.IDs) > 0 {
		if err := s.eventOnline(r.Context(), req.IDs, eventNow()); err != nil {
			return err
		}
	}
	return writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleInternalEventMatch(w http.ResponseWriter, r *http.Request) error {
	if err := s.internalOK(r); err != nil {
		return err
	}
	var req struct {
		Mid     string        `json:"mid"`
		Mode    string        `json:"mode"`
		Sec     int64         `json:"sec"`
		Players []eventPlayer `json:"players"`
	}
	if err := readJSON(r, &req, 32<<10); err != nil {
		return err
	}
	if err := s.eventMatch(r.Context(), req.Mid, req.Mode, req.Sec, req.Players, eventNow()); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) routeEvent(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/event/info", wrap(s.handleEventInfo))
	mux.HandleFunc("POST /v1/event/daily/claim", wrap(s.eventAct("event_daily", claimDaily)))
	mux.HandleFunc("POST /v1/event/quest/claim", wrap(s.eventAct("event_quest", claimQuest)))
	for path, fn := range map[string]eventClaim{"care/feed": claimCare, "plant/plant": claimPlant, "plant/harvest": claimHarvest,
		"marble/roll": claimRoll, "marble/slot": claimSlot, "fruit/claim": claimFruit,
		"egg/smash": claimSmash, "card/flip": claimFlip, "season/claim": claimSeason,
		"fish/cast": claimCast, "fish/pull": claimPull, "fish/prize": claimFishPrize} {
		game, _, _ := strings.Cut(path, "/")
		mux.HandleFunc("POST /v1/event/"+path, wrap(s.eventAct("event_"+game, fn)))
	}
	mux.HandleFunc("GET /v1/event/fish/top", wrap(s.handleFishTop))
	s.routeCouple(mux)
	mux.HandleFunc("POST /internal/event/online", wrap(s.handleInternalEventOnline))
	mux.HandleFunc("POST /internal/event/match", wrap(s.handleInternalEventMatch))
}
