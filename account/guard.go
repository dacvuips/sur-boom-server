package main

import (
	"encoding/json"
	"math"
	"time"
)

// Kiểm tra hồ sơ game gửi lên. Game tính thưởng ở máy người chơi (chơi được với máy), nên server không biết chính xác
// một trận được bao nhiêu — nhưng chặn được kiểu gian lận phổ biến: sửa file / bộ nhớ để có hàng triệu 💧, Xu, cấp
// tối đa, hay TỰ CỘNG Coin (Coin chỉ server cộng khi nạp). Giá trị vượt giới hạn bị cắt về mức cho phép và ghi
// profile_violations; game nhận lại hồ sơ đã cắt.
//
// Giới hạn tăng theo thời gian kể từ lần lưu trước: base + perMin * phút (tính tối đa maxMinutes phút).

type counterRule struct {
	def    float64 // giá trị khi hồ sơ mới (giống SaveData.load_profile)
	max    float64 // trần tuyệt đối
	base   float64 // tăng tối đa mỗi lần lưu
	perMin float64 // cộng thêm mỗi phút từ lần lưu trước
	twoWay bool    // giới hạn cả chiều giảm (rp)
	noGain bool    // không bao giờ được tăng từ phía game (cash)
}

const maxMinutes = 120

var counterRules = map[string]counterRule{
	"coins":  {def: 500, max: 2e9, base: 2000, perMin: 1500},
	"xu":     {def: 0, max: 2e9, base: 300, perMin: 200},
	"exp":    {def: 0, max: 2e9, base: 2000, perMin: 1500},
	"level":  {def: 1, max: 720, base: 3, perMin: 1},
	"wins":   {def: 0, max: 1e8, base: 3, perMin: 2},
	"losses": {def: 0, max: 1e8, base: 3, perMin: 2},
	"kills":  {def: 0, max: 1e9, base: 50, perMin: 40},
	"rp":     {def: 1000, max: 1e6, base: 100, perMin: 60, twoWay: true},
	"cash":   {def: 0, max: 2e9, noGain: true},
}

type violation struct {
	Field string  `json:"field"`
	Old   float64 `json:"old"`
	Sent  any     `json:"sent"`
	Kept  float64 `json:"kept"`
}

// guardProfile trả về hồ sơ đã kiểm tra (có thể đã cắt) và danh sách vi phạm. elapsed = thời gian từ lần lưu trước.
func guardProfile(old, sent map[string]any, elapsed time.Duration, gm bool) (map[string]any, []violation) {
	out := make(map[string]any, len(sent))
	for k, v := range sent {
		out[k] = v
	}
	if gm {
		return out, nil
	}
	mins := math.Min(math.Max(elapsed.Minutes(), 0), maxMinutes)
	var vs []violation
	for field, rule := range counterRules {
		prev, ok := num(old[field])
		if !ok {
			prev = rule.def
		}
		raw, present := sent[field]
		if !present {
			out[field] = int64(prev) // game không gửi trường này -> giữ giá trị cũ (không để xoá Coin bằng cách bỏ trường)
			continue
		}
		v, ok := num(raw)
		kept := v
		switch {
		case !ok || v < 0 || v != math.Trunc(v):
			kept = prev
		case rule.noGain && v > prev:
			kept = prev
		case !rule.noGain && v > prev+rule.base+rule.perMin*mins:
			kept = prev + rule.base + rule.perMin*mins
		case rule.twoWay && v < prev-rule.base-rule.perMin*mins:
			kept = math.Max(0, prev-rule.base-rule.perMin*mins)
		}
		kept = math.Min(kept, rule.max)
		if kept != v || !ok {
			vs = append(vs, violation{Field: field, Old: prev, Sent: raw, Kept: kept})
		}
		out[field] = int64(kept)
	}
	return out, vs
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	}
	return 0, false
}
