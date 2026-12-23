package main

import "time"

// Kênh Sự Kiện: 8 chế độ vui, mỗi ngày (0h Việt Nam) mở funPerDay chế độ. Công thức PHẢI giống scripts/world/fun.gd của game.
var funList = []string{"snow", "rabbit", "clover", "goldflag", "lava", "bula", "worm", "hedgehog"}

const funPerDay = 2

const errNotToday codeErr = "not_today"

// FUN_ALL=1 (máy dev): mở hết, khỏi chờ đúng ngày.
var funAll = env("FUN_ALL", "") == "1"

func init() {
	for _, m := range funList {
		worldModes[m] = true
	}
}

func isFun(mode string) bool {
	for _, m := range funList {
		if m == mode {
			return true
		}
	}
	return false
}

func funOnDay(day int64) []string {
	out := make([]string, 0, funPerDay)
	for k := int64(0); k < funPerDay; k++ {
		out = append(out, funList[(day*funPerDay+k)%int64(len(funList))])
	}
	return out
}

func funDay(t time.Time) int64 { return (t.Unix() + 7*3600) / 86400 }

// funOpen: chế độ vui mode có mở lúc t không. Nới 2 phút quanh nửa đêm cho máy chạy lệch giờ / người đang bấm vào.
func funOpen(mode string, t time.Time) bool {
	for _, x := range []time.Time{t, t.Add(-2 * time.Minute), t.Add(2 * time.Minute)} {
		for _, m := range funOnDay(funDay(x)) {
			if m == mode {
				return true
			}
		}
	}
	return false
}
