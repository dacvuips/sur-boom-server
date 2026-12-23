package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// 4 event ở sảnh (khung chung: event.go; quà, mốc: events.json; luật gốc: bom-godot/docs/EVENT_GOC.md)
//   care   POST /v1/event/care/feed                 10 phút online = 1 cơm (tối đa 11/ngày), mỗi cơm 1 quà; đủ 11 lần +1 thẻ, 8 thẻ = thú cưng
//   plant  POST /v1/event/plant/plant   {tree}      trồng cây normal | star (star tốn 1 hạt giống ngôi sao)
//          POST /v1/event/plant/harvest {tree}      hái mọi quả đã chín; 0h đêm cây và quả biến mất
//   marble POST /v1/event/marble/roll               lăn 1 xúc xắc: server ra số, quân đi, phát quà ô đến
//          POST /v1/event/marble/slot   {slot}      mở hòm thưởng khi gom đủ hòm báu
//   fruit  POST /v1/event/fruit/claim   {slot}      hái quả tuần: đủ nhiệm vụ trong tuần + nộp vật phẩm
// Mọi số ngẫu nhiên do server bốc (crypto/rand); máy chỉ diễn lại kết quả.

const starSeed = "star_seed" // Hạt giống ngôi sao: mua bằng 💧, không bán / giao dịch được (noTrade)

type marbleCell struct {
	Chest int64       `json:"chest,omitempty"`
	Dice  int64       `json:"dice,omitempty"`
	Pool  []eventGift `json:"pool,omitempty"` // bốc 1
}

type marbleSlot struct {
	Need int64       `json:"need"`
	Rw   []eventGift `json:"rw"`
}

type plantTree struct {
	Sec    int64       `json:"sec"`    // giây online ra 1 quả
	Fruits []eventGift `json:"fruits"` // theo thứ tự chín
	Star   []eventGift `json:"star"`   // quả sao cuối cùng: bốc 1
}

type fruitRow struct {
	Kind string    `json:"kind"`
	Need int64     `json:"need"`
	Item string    `json:"item"` // nộp
	N    int64     `json:"n"`
	Rw   eventGift `json:"rw"`
}

type gamesConf struct {
	Care struct {
		Sec     int64       `json:"sec"`
		Max     int64       `json:"max"`
		Pool    []eventGift `json:"pool"`
		Full    []eventGift `json:"full"` // đủ số lần trong ngày
		Cards   int64       `json:"cards"`
		Forever eventGift   `json:"forever"`
	} `json:"care"`
	Plant  map[string]plantTree `json:"plant"`
	Marble struct {
		Login    int64        `json:"login"`
		PerMatch int64        `json:"per_match"`
		MaxLaps  int64        `json:"max_laps"`
		MaxDice  int64        `json:"max_dice"`
		Cells    []marbleCell `json:"cells"`
		Slots    []marbleSlot `json:"slots"`
	} `json:"marble"`
	Fruit []fruitRow `json:"fruit"`
}

func (c *gamesConf) check(gifts func(where string, g []eventGift) error, kinds []string) error {
	if c.Care.Sec <= 0 || c.Care.Max <= 0 || c.Care.Cards <= 0 {
		return errors.New("care: thiếu mốc")
	}
	lists := map[string][]eventGift{"care pool": c.Care.Pool, "care full": c.Care.Full, "care forever": {c.Care.Forever}}
	for _, k := range []string{"normal", "star"} {
		t := c.Plant[k]
		if t.Sec <= 0 {
			return fmt.Errorf("plant %s: thiếu", k)
		}
		lists["plant "+k], lists["plant sao "+k] = t.Fruits, t.Star
	}
	m := c.Marble
	if m.Login <= 0 || m.PerMatch <= 0 || m.MaxLaps <= 0 || m.MaxDice <= 0 || len(m.Cells) < 7 || len(m.Slots) == 0 {
		return errors.New("marble: thiếu mốc")
	}
	for i, cell := range m.Cells {
		if cell.Chest <= 0 && cell.Dice <= 0 {
			lists[fmt.Sprintf("marble ô %d", i+1)] = cell.Pool
		}
	}
	for i, s := range m.Slots {
		if s.Need <= 0 || (i > 0 && s.Need <= m.Slots[i-1].Need) {
			return errors.New("marble: mốc hòm thưởng phải tăng dần")
		}
		lists[fmt.Sprintf("marble hòm %d", i+1)] = s.Rw
	}
	for i, f := range c.Fruit {
		if _, ok := shopCatalog.byStock[f.Item]; !ok || f.N < 1 || f.Need < 1 || !slices.Contains(kinds, f.Kind) {
			return fmt.Errorf("fruit %d sai", i+1)
		}
		lists[fmt.Sprintf("fruit %d", i+1)] = []eventGift{f.Rw}
	}
	for where, g := range lists {
		if err := gifts(where, g); err != nil {
			return err
		}
	}
	return nil
}

func pick(pool []eventGift) (eventGift, error) {
	i, err := randIndex(len(pool))
	if err != nil {
		return eventGift{}, err
	}
	return pool[i], nil
}

// ---------------------------------------------------------------- nuôi mèo

type careState struct {
	Day   string `json:"day"`
	Fed   int64  `json:"fed"`
	Cards int64  `json:"cards"`
}

func (c careState) view(day string) careState {
	if c.Day != day {
		c.Day, c.Fed = day, 0
	}
	return c
}

func careRice(online, fed int64) int64 {
	return max(0, min(eventCfg.Care.Max, online/eventCfg.Care.Sec)-fed)
}

func claimCare(ctx context.Context, tx pgx.Tx, p *gameProfile, _ eventReq, now time.Time) (claimed, error) {
	day := eventDay(now)
	var c careState
	if err := lockEvent(ctx, tx, p.accountID, "care", &c); err != nil {
		return claimed{}, err
	}
	c = c.view(day)
	st, err := readDay(ctx, tx, p.accountID, day)
	if err != nil {
		return claimed{}, err
	}
	if careRice(st.Online, c.Fed) < 1 {
		if c.Fed >= eventCfg.Care.Max {
			return claimed{}, errEventClaimed
		}
		return claimed{}, errEventEarly
	}
	g, err := pick(eventCfg.Care.Pool)
	if err != nil {
		return claimed{}, err
	}
	gifts := []eventGift{g}
	c.Fed++
	if c.Fed == eventCfg.Care.Max {
		gifts = append(gifts, eventCfg.Care.Full...)
		if c.Cards++; c.Cards >= eventCfg.Care.Cards {
			c.Cards = 0
			gifts = append(gifts, eventCfg.Care.Forever)
		}
	}
	return claimed{gifts: gifts}, saveEvent(ctx, tx, p.accountID, "care", c)
}

// ---------------------------------------------------------------- trồng cây

type treeState struct {
	At    int64 `json:"at"` // giây online trong ngày lúc trồng
	Taken int   `json:"taken"`
}

type plantState struct {
	Day   string               `json:"day"`
	Trees map[string]treeState `json:"trees"`
}

func (s plantState) view(day string) plantState {
	if s.Day != day || s.Trees == nil { // 0h đêm: cây và quả biến mất
		s.Day, s.Trees = day, map[string]treeState{}
	}
	return s
}

func (t plantTree) total() int { return len(t.Fruits) + 1 } // + quả sao

func (t plantTree) ripe(online int64, st treeState) int {
	return int(min(int64(t.total()), max(0, online-st.At)/t.Sec))
}

func plantLock(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, day string) (plantState, plantTree, dayStats, error) {
	var s plantState
	t, ok := eventCfg.Plant[req.Tree]
	if !ok {
		return s, t, dayStats{}, errBadRequest
	}
	if err := lockEvent(ctx, tx, p.accountID, "plant", &s); err != nil {
		return s, t, dayStats{}, err
	}
	st, err := readDay(ctx, tx, p.accountID, day)
	return s.view(day), t, st, err
}

func claimPlant(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, now time.Time) (claimed, error) {
	s, _, st, err := plantLock(ctx, tx, p, req, eventDay(now))
	if err != nil {
		return claimed{}, err
	}
	if _, ok := s.Trees[req.Tree]; ok {
		return claimed{}, errEventPlanted // mỗi ngày trồng mỗi loại một cây
	}
	if req.Tree == "star" {
		if p.stock(starSeed) < 1 {
			return claimed{}, errEventNoSeed
		}
		p.addStock(starSeed, -1)
		if err := writeLedger(ctx, tx, p.accountID, ledgerRow{Kind: "event_plant", Item: starSeed, Qty: -1}); err != nil {
			return claimed{}, err
		}
	}
	s.Trees[req.Tree] = treeState{At: st.Online}
	return claimed{}, saveEvent(ctx, tx, p.accountID, "plant", s)
}

func claimHarvest(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, now time.Time) (claimed, error) {
	s, t, st, err := plantLock(ctx, tx, p, req, eventDay(now))
	if err != nil {
		return claimed{}, err
	}
	tree, ok := s.Trees[req.Tree]
	if !ok {
		return claimed{}, errEventNoTree
	}
	ripe := t.ripe(st.Online, tree)
	if ripe <= tree.Taken {
		if tree.Taken >= t.total() {
			return claimed{}, errEventClaimed
		}
		return claimed{}, errEventEarly
	}
	var gifts []eventGift
	for i := tree.Taken; i < ripe; i++ {
		if i < len(t.Fruits) {
			gifts = append(gifts, t.Fruits[i])
			continue
		}
		g, err := pick(t.Star)
		if err != nil {
			return claimed{}, err
		}
		gifts = append(gifts, g)
	}
	tree.Taken = ripe
	s.Trees[req.Tree] = tree
	return claimed{gifts: gifts}, saveEvent(ctx, tx, p.accountID, "plant", s)
}

// ---------------------------------------------------------------- đảo kho báu

type marbleState struct {
	Day    string `json:"day"`
	Dice   int64  `json:"dice"`
	Pos    int    `json:"pos"` // 0 = Start (chưa đi), 1..số ô
	Laps   int64  `json:"laps"`
	Chests int64  `json:"chests"`
	Slots  []int  `json:"slots"` // hòm thưởng đã mở trong lượt gom này
}

func (m *marbleState) addDice(n int64) { m.Dice = min(eventCfg.Marble.MaxDice, m.Dice+n) }

// roll sang ngày mới: tặng xúc xắc đăng nhập, tính lại số vòng. true = có đổi (phải lưu).
func (m *marbleState) newDay(day string) bool {
	if m.Day == day {
		return false
	}
	m.Day, m.Laps = day, 0
	m.addDice(eventCfg.Marble.Login)
	return true
}

// marbleLogin: hỏi trạng thái event lần đầu trong ngày = đăng nhập -> tặng xúc xắc.
func marbleLogin(ctx context.Context, tx pgx.Tx, id int64, day string) error {
	var same bool
	err := tx.QueryRow(ctx, `SELECT data->>'day' = $2 FROM event_state WHERE account_id=$1 AND event='marble'`, id, day).Scan(&same)
	if err == nil && same {
		return nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return marbleAdd(ctx, tx, id, day, 0)
}

func marbleAdd(ctx context.Context, tx pgx.Tx, id int64, day string, dice int64) error {
	var m marbleState
	if err := lockEvent(ctx, tx, id, "marble", &m); err != nil {
		return err
	}
	if !m.newDay(day) && dice == 0 {
		return nil
	}
	m.addDice(dice)
	return saveEvent(ctx, tx, id, "marble", m)
}

func claimRoll(ctx context.Context, tx pgx.Tx, p *gameProfile, _ eventReq, now time.Time) (claimed, error) {
	var m marbleState
	if err := lockEvent(ctx, tx, p.accountID, "marble", &m); err != nil {
		return claimed{}, err
	}
	m.newDay(eventDay(now))
	if m.Laps >= eventCfg.Marble.MaxLaps {
		return claimed{}, errEventLaps
	}
	if m.Dice < 1 {
		return claimed{}, errEventNoDice
	}
	n, err := randIndex(6)
	if err != nil {
		return claimed{}, err
	}
	n++
	m.Dice--
	from := m.Pos
	m.Pos += n
	if cells := len(eventCfg.Marble.Cells); m.Pos > cells { // qua Start
		m.Pos -= cells
		m.Laps++
	}
	cell := eventCfg.Marble.Cells[m.Pos-1]
	c := claimed{extra: map[string]any{"roll": n, "from": from, "to": m.Pos}}
	give := func(g eventGift) {
		if g.Chest > 0 {
			m.Chests += g.Chest
			c.shown = append(c.shown, map[string]any{"k": "chest", "n": g.Chest})
		} else if g.Dice > 0 {
			m.addDice(g.Dice)
			c.shown = append(c.shown, map[string]any{"k": "dice", "n": g.Dice})
		} else {
			c.gifts = append(c.gifts, g)
		}
	}
	if cell.Chest > 0 || cell.Dice > 0 {
		give(eventGift{Chest: cell.Chest, Dice: cell.Dice})
	} else {
		g, err := pick(cell.Pool)
		if err != nil {
			return claimed{}, err
		}
		give(g)
	}
	return c, saveEvent(ctx, tx, p.accountID, "marble", m)
}

func claimSlot(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, now time.Time) (claimed, error) {
	slots := eventCfg.Marble.Slots
	if req.Slot < 0 || req.Slot >= len(slots) {
		return claimed{}, errBadRequest
	}
	var m marbleState
	if err := lockEvent(ctx, tx, p.accountID, "marble", &m); err != nil {
		return claimed{}, err
	}
	m.newDay(eventDay(now))
	if slices.Contains(m.Slots, req.Slot) {
		return claimed{}, errEventClaimed
	}
	if m.Chests < slots[req.Slot].Need {
		return claimed{}, errEventEarly
	}
	m.Slots = append(m.Slots, req.Slot)
	if len(m.Slots) == len(slots) { // mở hết: trừ số hòm của mốc cao nhất, gom lượt mới
		m.Chests -= slots[len(slots)-1].Need
		m.Slots = nil
	}
	return claimed{gifts: slots[req.Slot].Rw}, saveEvent(ctx, tx, p.accountID, "marble", m)
}

// ---------------------------------------------------------------- hái quả (theo tuần, thứ Hai -> Chủ nhật)

type fruitState struct {
	Week string `json:"week"` // ngày thứ Hai
	Done []int  `json:"done"`
}

func eventWeek(now time.Time) string {
	t := now.In(vnZone)
	return t.AddDate(0, 0, -(int(t.Weekday())+6)%7).Format("2006-01-02")
}

func (f fruitState) view(week string) fruitState {
	if f.Week != week {
		f.Week, f.Done = week, nil
	}
	return f
}

func readWeek(ctx context.Context, tx pgx.Tx, id int64, week string) (dayStats, error) {
	var d dayStats
	err := tx.QueryRow(ctx, `SELECT COALESCE(sum(matches),0), COALESCE(sum(wins),0), COALESCE(sum(kills),0), COALESCE(sum(boxes),0), COALESCE(sum(rescues),0)
		FROM event_daily WHERE account_id=$1 AND day >= $2::text::date AND day < $2::text::date + 7`, id, week).
		Scan(&d.Matches, &d.Wins, &d.Kills, &d.Boxes, &d.Rescues)
	return d, err
}

func claimFruit(ctx context.Context, tx pgx.Tx, p *gameProfile, req eventReq, now time.Time) (claimed, error) {
	if req.Slot < 0 || req.Slot >= len(eventCfg.Fruit) {
		return claimed{}, errBadRequest
	}
	row, week := eventCfg.Fruit[req.Slot], eventWeek(now)
	var f fruitState
	if err := lockEvent(ctx, tx, p.accountID, "fruit", &f); err != nil {
		return claimed{}, err
	}
	f = f.view(week)
	if slices.Contains(f.Done, req.Slot) {
		return claimed{}, errEventClaimed
	}
	st, err := readWeek(ctx, tx, p.accountID, week)
	if err != nil {
		return claimed{}, err
	}
	if st.of(row.Kind) < row.Need {
		return claimed{}, errEventEarly
	}
	if p.stock(row.Item) < row.N {
		return claimed{}, errNotOwned
	}
	p.addStock(row.Item, -row.N)
	if err := writeLedger(ctx, tx, p.accountID, ledgerRow{Kind: "event_fruit", Item: row.Item, Qty: -row.N}); err != nil {
		return claimed{}, err
	}
	f.Done = append(f.Done, req.Slot)
	return claimed{gifts: []eventGift{row.Rw}}, saveEvent(ctx, tx, p.accountID, "fruit", f)
}

var (
	errEventPlanted = newErr(http.StatusConflict, "event_planted", "Hôm nay đã trồng cây này rồi")
	errEventNoTree  = newErr(http.StatusConflict, "event_no_tree", "Chưa trồng cây này")
	errEventNoSeed  = newErr(http.StatusConflict, "event_no_seed", "Cần Hạt giống ngôi sao")
	errEventNoDice  = newErr(http.StatusConflict, "event_no_dice", "Hết xúc xắc")
	errEventLaps    = newErr(http.StatusConflict, "event_laps", "Hôm nay đã đi đủ vòng")
)

// ---------------------------------------------------------------- trạng thái cho game

type gamesState struct {
	care   careState
	plant  plantState
	marble marbleState
	fruit  fruitState
	egg    eggState // event_luck.go
	card   cardState
}

func gamesInfo(ctx context.Context, tx pgx.Tx, id int64, g gamesState, st dayStats, now time.Time) (map[string]any, error) {
	day, week, cfg := eventDay(now), eventWeek(now), &eventCfg.gamesConf
	g.care, g.plant, g.fruit = g.care.view(day), g.plant.view(day), g.fruit.view(week)
	g.marble.newDay(day)
	wk, err := readWeek(ctx, tx, id, week)
	if err != nil {
		return nil, err
	}
	p, err := readProfile(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	trees := map[string]any{}
	for k, t := range cfg.Plant {
		row := map[string]any{"sec": t.Sec, "fruits": t.Fruits, "total": t.total(), "planted": false, "at": 0, "ripe": 0, "taken": 0}
		if ts, ok := g.plant.Trees[k]; ok {
			row["planted"], row["at"], row["taken"], row["ripe"] = true, ts.At, ts.Taken, t.ripe(st.Online, ts)
		}
		trees[k] = row
	}
	fruit := []map[string]any{}
	for i, f := range cfg.Fruit {
		fruit = append(fruit, map[string]any{"kind": f.Kind, "need": f.Need, "n": min(wk.of(f.Kind), f.Need), "item": f.Item,
			"give": f.N, "have": p.stock(f.Item), "rw": f.Rw, "done": slices.Contains(g.fruit.Done, i)})
	}
	slots := []map[string]any{}
	for i, s := range cfg.Marble.Slots {
		slots = append(slots, map[string]any{"need": s.Need, "rw": s.Rw, "done": slices.Contains(g.marble.Slots, i)})
	}
	out := map[string]any{
		"care": map[string]any{"sec": cfg.Care.Sec, "max": cfg.Care.Max, "fed": g.care.Fed, "rice": careRice(st.Online, g.care.Fed),
			"cards": g.care.Cards, "cards_need": cfg.Care.Cards, "forever": cfg.Care.Forever.Own},
		"plant": map[string]any{"trees": trees, "seeds": p.stock(starSeed), "price": shopCatalog.byStock[starSeed].Price},
		"marble": map[string]any{"dice": g.marble.Dice, "pos": g.marble.Pos, "laps": g.marble.Laps, "max_laps": cfg.Marble.MaxLaps,
			"chests": g.marble.Chests, "slots": slots, "cells": len(cfg.Marble.Cells), "per_match": cfg.Marble.PerMatch,
			"matches": st.Matches % cfg.Marble.PerMatch},
		"fruit": fruit,
	}
	maps.Copy(out, luckInfo(p, g.egg, g.card, now))
	return out, nil
}
