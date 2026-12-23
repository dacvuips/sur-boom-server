package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// Mùa lễ (khung chung: event.go; ngày + quà: "seasons" trong events.json)
//   POST /v1/event/season/claim    trong mùa, mỗi ngày online đủ need_sec thì nhận 1 ô quà theo thứ tự; nghỉ một ngày không mất ô.
//                                  Ngày lễ (x2) quà nhân đôi. Hết mùa thì đóng, năm sau bắt đầu lại từ ô 1.
// Mã mùa (season.id trong /v1/event/info) cũng là thứ game dùng để bật tuyết, trang trí sảnh và bản đồ mùa.

type seasonConf struct {
	ID      string        `json:"id"`
	From    string        `json:"from"` // "MM-DD" giờ Việt Nam, tính cả hai đầu; from > to = vắt qua năm mới
	To      string        `json:"to"`
	X2      []string      `json:"x2"`
	NeedSec int64         `json:"need_sec"`
	Cells   [][]eventGift `json:"cells"`
}

type seasonsConf struct {
	Seasons []seasonConf `json:"seasons"`
}

func (c *seasonsConf) check(gifts func(where string, g []eventGift) error) error {
	for _, s := range c.Seasons {
		if s.ID == "" || s.NeedSec <= 0 || len(s.Cells) == 0 {
			return fmt.Errorf("mùa %q: thiếu mốc", s.ID)
		}
		for _, d := range append([]string{s.From, s.To}, s.X2...) {
			if t, err := time.Parse("01-02", d); err != nil || t.Format("01-02") != d {
				return fmt.Errorf("mùa %s: ngày sai %q", s.ID, d)
			}
		}
		for i, cell := range s.Cells {
			if err := gifts(fmt.Sprintf("%s ô %d", s.ID, i+1), cell); err != nil {
				return err
			}
		}
	}
	return nil
}

// at: mùa đang mở (nil = không có) và khoá của lần mở này, ví dụ "xmas-2026" (năm mùa bắt đầu).
func (c *seasonsConf) at(now time.Time) (*seasonConf, string) {
	t := now.In(vnZone)
	d := t.Format("01-02")
	for i := range c.Seasons {
		s, year := &c.Seasons[i], t.Year()
		in := s.From <= d && d <= s.To
		if s.From > s.To {
			in = d >= s.From || d <= s.To
			if d <= s.To {
				year--
			}
		}
		if in {
			return s, fmt.Sprintf("%s-%d", s.ID, year)
		}
	}
	return nil, ""
}

type seasonState struct {
	Key  string `json:"key"`
	N    int    `json:"n"`
	Last string `json:"last"`
}

func seasonView(v seasonState, key string) seasonState {
	if v.Key != key {
		return seasonState{Key: key}
	}
	return v
}

func (s *seasonConf) x2(now time.Time) bool {
	return slices.Contains(s.X2, now.In(vnZone).Format("01-02"))
}

func seasonInfo(v seasonState, now time.Time) any {
	s, key := eventCfg.seasonsConf.at(now)
	if s == nil {
		return nil
	}
	v = seasonView(v, key)
	return map[string]any{"id": s.ID, "to": s.To, "n": v.N, "done": v.Last == eventDay(now), "need": s.NeedSec, "x2": s.x2(now), "cells": s.Cells}
}

var errEventOff = newErr(http.StatusConflict, "event_off", "Sự kiện này chưa mở")

func claimSeason(ctx context.Context, tx pgx.Tx, p *gameProfile, _ eventReq, now time.Time) (claimed, error) {
	s, key := eventCfg.seasonsConf.at(now)
	if s == nil {
		return claimed{}, errEventOff
	}
	var v seasonState
	if err := lockEvent(ctx, tx, p.accountID, "season", &v); err != nil {
		return claimed{}, err
	}
	v = seasonView(v, key)
	day := eventDay(now)
	if v.Last == day || v.N >= len(s.Cells) {
		return claimed{}, errEventClaimed
	}
	st, err := readDay(ctx, tx, p.accountID, day)
	if err != nil {
		return claimed{}, err
	}
	if st.Online < s.NeedSec {
		return claimed{}, errEventEarly
	}
	c := claimed{gifts: s.Cells[v.N], mult: 1}
	if s.x2(now) {
		c.mult = 2
	}
	v.N, v.Last = v.N+1, day
	return c, saveEvent(ctx, tx, p.accountID, "season", v)
}
