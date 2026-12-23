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

// Event may mắn (khung chung: event.go; bảng tỉ lệ: events.json)
//   egg   POST /v1/event/egg/smash  {slot 0-4}  tốn 1 búa đập 1 quả; ngày sự kiện (x2_days) 1 búa đập được 2 quả.
//                                               Đủ gold_every quả thường thì tới 1 mẻ 5 Trứng Vàng miễn phí
//   card  POST /v1/event/card/flip  {slot 0-2}  thắng trận qua server có card.chance % được 1 lượt lật thẻ
// Bảng tỉ lệ gửi cho game đúng như server dùng để bốc (nút Tỉ lệ). Ba thẻ được bốc sẵn lúc xong trận,
// game chỉ biết có mấy lượt; lật thẻ nào nhận đúng thẻ đó rồi mới lộ hai thẻ còn lại.

const eggHammer = "egg_hammer" // Búa đập trứng: mua bằng 💧 hoặc quà điểm danh, không bán / giao dịch được

const eggBatch = 5

type eventRoll struct {
	W int64 `json:"w"`
	eventGift
}

type luckConf struct {
	Egg struct {
		GoldEvery int64          `json:"gold_every"` // bội của eggBatch
		X2Days    []time.Weekday `json:"x2_days"`    // 0 = Chủ nhật
		Table     []eventRoll    `json:"table"`
		Gold      []eventRoll    `json:"gold"`
	} `json:"egg"`
	Card struct {
		Chance  int         `json:"chance"` // % mỗi trận thắng
		MaxDay  int         `json:"max_day"`
		MaxWait int         `json:"max_wait"`
		Table   []eventRoll `json:"table"`
	} `json:"card"`
}

func (c *luckConf) check(gifts func(where string, g []eventGift) error) error {
	if c.Egg.GoldEvery <= 0 || c.Egg.GoldEvery%eggBatch != 0 {
		return errors.New("egg: gold_every phải chia hết cho 5")
	}
	if c.Card.Chance < 0 || c.Card.Chance > 100 || c.Card.MaxDay < 1 || c.Card.MaxWait < 1 {
		return errors.New("card: thiếu mốc")
	}
	for where, t := range map[string][]eventRoll{"egg": c.Egg.Table, "egg vàng": c.Egg.Gold, "card": c.Card.Table} {
		var g []eventGift
		for _, r := range t {
			if r.W <= 0 {
				return fmt.Errorf("%s: tỉ lệ phải > 0", where)
			}
			g = append(g, r.eventGift)
		}
		if err := gifts(where, g); err != nil {
			return err
		}
	}
	return nil
}

func rollTotal(t []eventRoll) int64 {
	n := int64(0)
	for _, r := range t {
		n += r.W
	}
	return n
}

func roll(t []eventRoll) (eventGift, error) {
	i, err := randIndex(int(rollTotal(t)))
	if err != nil {
		return eventGift{}, err
	}
	at := int64(i)
	for _, r := range t {
		if at < r.W {
			return r.eventGift, nil
		}
		at -= r.W
	}
	return eventGift{}, errors.New("bảng tỉ lệ rỗng")
}

// ---------------------------------------------------------------- đập trứng

type eggState struct {
	Broken []int `json:"broken"` // quả đã đập trong mẻ
	Hits   int64 `json:"hits"`   // quả thường đã đập, đếm tới mẻ vàng
	Gold   bool  `json:"gold"`   // mẻ đang bày là Trứng Vàng
	Free   int64 `json:"free"`   // lượt đập còn lại của cây búa đã dùng (ngày sự kiện)
}

func eggX2(now time.Time) bool {
	return slices.Contains(eventCfg.Egg.X2Days, now.In(vnZone).Weekday())
}

func claimSmash(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, now time.Time) (claimed, error) {
	if req.Slot < 0 || req.Slot >= eggBatch {
		return claimed{}, errBadRequest
	}
	var e eggState
	if err := lockEvent(ctx, tx, p.accountID, "egg", &e); err != nil {
		return claimed{}, err
	}
	if slices.Contains(e.Broken, req.Slot) {
		return claimed{}, errEventClaimed
	}
	table := eventCfg.Egg.Table
	switch {
	case e.Gold:
		table = eventCfg.Egg.Gold
	case e.Free > 0:
		e.Free--
	default:
		if p.stock(eggHammer) < 1 {
			return claimed{}, errEventNoHammer
		}
		p.addStock(eggHammer, -1)
		if err := writeLedger(ctx, tx, p.accountID, ledgerRow{Kind: "event_egg", Item: eggHammer, Qty: -1}); err != nil {
			return claimed{}, err
		}
		if eggX2(now) {
			e.Free = 1
		}
	}
	g, err := roll(table)
	if err != nil {
		return claimed{}, err
	}
	c := claimed{gifts: []eventGift{g}, extra: map[string]any{"slot": req.Slot, "gold": e.Gold}}
	if !e.Gold {
		e.Hits++
	}
	if e.Broken = append(e.Broken, req.Slot); len(e.Broken) == eggBatch { // hết mẻ: bày mẻ mới
		e.Broken = nil
		if e.Gold {
			e.Gold = false
		} else if e.Hits >= eventCfg.Egg.GoldEvery {
			e.Gold, e.Hits = true, 0
		}
	}
	return c, saveEvent(ctx, tx, p.accountID, "egg", e)
}

// ---------------------------------------------------------------- lật thẻ

type cardState struct {
	Day  string        `json:"day"`
	N    int           `json:"n"` // lượt đã được trong ngày
	Wait [][]eventGift `json:"wait"`
}

// cardWin: vừa thắng một trận -> may mắn thì được 1 lượt lật (gọi trong eventMatch).
func cardWin(ctx context.Context, tx pgx.Tx, id int64, day string) error {
	cfg := &eventCfg.Card
	i, err := randIndex(100)
	if err != nil || i >= cfg.Chance {
		return err
	}
	var c cardState
	if err := lockEvent(ctx, tx, id, "card", &c); err != nil {
		return err
	}
	if c.Day != day {
		c.Day, c.N = day, 0
	}
	if c.N >= cfg.MaxDay || len(c.Wait) >= cfg.MaxWait {
		return nil
	}
	set := make([]eventGift, 3)
	for k := range set {
		if set[k], err = roll(cfg.Table); err != nil {
			return err
		}
	}
	c.N++
	c.Wait = append(c.Wait, set)
	return saveEvent(ctx, tx, id, "card", c)
}

func claimFlip(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, _ time.Time) (claimed, error) {
	var c cardState
	if err := lockEvent(ctx, tx, p.accountID, "card", &c); err != nil {
		return claimed{}, err
	}
	if len(c.Wait) == 0 {
		return claimed{}, errEventNoCard
	}
	set := c.Wait[0]
	if req.Slot < 0 || req.Slot >= len(set) {
		return claimed{}, errBadRequest
	}
	c.Wait = c.Wait[1:]
	return claimed{gifts: []eventGift{set[req.Slot]}, extra: map[string]any{"slot": req.Slot, "cards": set}},
		saveEvent(ctx, tx, p.accountID, "card", c)
}

var (
	errEventNoHammer = newErr(http.StatusConflict, "event_no_hammer", "Không có búa đập trứng")
	errEventNoCard   = newErr(http.StatusConflict, "event_no_card", "Không có lượt lật thẻ nào")
)

func luckInfo(p *gameProfile, e eggState, c cardState, now time.Time) map[string]any {
	if e.Broken == nil {
		e.Broken = []int{}
	}
	return map[string]any{
		"egg": map[string]any{"broken": e.Broken, "batch": eggBatch, "hits": e.Hits, "gold_every": eventCfg.Egg.GoldEvery, "is_gold": e.Gold,
			"free": e.Free, "x2": eggX2(now), "x2_days": eventCfg.Egg.X2Days, "hammers": p.stock(eggHammer),
			"price": shopCatalog.byStock[eggHammer].Price, "table": eventCfg.Egg.Table, "gold": eventCfg.Egg.Gold},
		"card": map[string]any{"wait": len(c.Wait), "chance": eventCfg.Card.Chance, "max_day": eventCfg.Card.MaxDay, "table": eventCfg.Card.Table},
	}
}
