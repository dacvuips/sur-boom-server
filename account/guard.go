package main

import (
	"encoding/json"
	"math"
	"strings"
	"time"
)

// Kiểm tra hồ sơ game gửi lên. Game tính thưởng ở máy người chơi (chơi được với máy), nên server không biết chính xác
// một trận được bao nhiêu — nhưng chặn được kiểu gian lận phổ biến: sửa file / bộ nhớ để có hàng triệu 💧, Xu, cấp
// tối đa, hay TỰ CỘNG Coin (Coin chỉ server cộng khi nạp). Giá trị vượt giới hạn bị cắt về mức cho phép và ghi
// profile_violations; game nhận lại hồ sơ đã cắt.
//
// Hạn mức tăng tích theo THỜI GIAN (guardBank, cột profiles.guard), không theo số lần lưu: mỗi trường có base sẵn, mỗi phút
// thêm perMin, dồn tối đa maxMinutes phút; tăng bao nhiêu thì trừ bấy nhiêu. Lưu 30 lần/phút hay 1 lần/giờ cũng được chừng đó.
// (Bản đầu cho sẵn base ở MỖI lần lưu: máy sửa lưu liên tục là in được 60.000 💧/phút.)
// Thêm trần mỗi ngày (day) cho thứ đổi được ra đồ: chơi thật cả ngày cũng không tới.

type counterRule struct {
	def    float64 // giá trị khi hồ sơ mới (giống SaveData.load_profile)
	max    float64 // trần tuyệt đối
	base   float64 // hạn mức có sẵn
	perMin float64 // hạn mức thêm mỗi phút
	day    float64 // hạn mức mỗi ngày (0 = không đặt)
	twoWay bool    // giới hạn cả chiều giảm (rp)
	noGain bool    // không bao giờ được tăng từ phía game (cash)
}

const (
	maxMinutes = 120
	extPrice   = 2000 // giá một khối ô mở rộng (BagItems.EXT_PRICE)
	extMax     = 4
)

var counterRules = map[string]counterRule{
	"coins":  {def: 500, max: 2e9, base: 2000, perMin: 1500, day: 60000},
	"xu":     {def: 0, max: 2e9, base: 300, perMin: 200, day: 30000},
	"exp":    {def: 0, max: 2e9, base: 2000, perMin: 1500, day: 60000},
	"level":  {def: 1, max: 720, base: 3, perMin: 1},
	"wins":   {def: 0, max: 1e8, base: 3, perMin: 2},
	"losses": {def: 0, max: 1e8, base: 3, perMin: 2},
	"kills":  {def: 0, max: 1e9, base: 50, perMin: 40},
	"rp":     {def: 1000, max: 1e6, base: 100, perMin: 60, twoWay: true},
	"cash":   {def: 0, max: 2e9, noGain: true},
}

// guardBank: hạn mức còn lại của một tài khoản. Trường chưa có trong Left = đầy theo thời gian từ Start.
type guardBank struct {
	Start float64            `json:"s"` // giây unix
	At    float64            `json:"t"`
	Left  map[string]float64 `json:"l,omitempty"`
}

func newGuardBank(start time.Time) *guardBank {
	t := float64(start.UnixMilli()) / 1000
	return &guardBank{Start: t, At: t}
}

const dayKey = "@d"

// rateOf: hạn mức có sẵn, thêm mỗi phút, đầy.
func rateOf(key string) (base, perMin, full float64) {
	if f, ok := strings.CutSuffix(key, dayKey); ok {
		day := counterRules[f].day
		return day, day / 1440, day
	}
	if strings.HasPrefix(key, "stock.") {
		return stockBase, stockPerMin, stockBase + stockPerMin*maxMinutes
	}
	r := counterRules[key]
	return r.base, r.perMin, r.base + r.perMin*maxMinutes
}

// tick đưa mọi hạn mức về lúc now (cộng phần tích thêm).
func (b *guardBank) tick(now time.Time) {
	t := math.Max(float64(now.UnixMilli())/1000, b.At)
	old := (t-b.Start)/60 >= maxMinutes
	for k, v := range b.Left {
		_, perMin, full := rateOf(k)
		v += perMin * (t - b.At) / 60
		if v >= full && old {
			delete(b.Left, k) // đầy lại: khỏi lưu
			continue
		}
		b.Left[k] = math.Min(v, full)
	}
	b.At = t
}

func (b *guardBank) leftOf(key string) float64 {
	if v, ok := b.Left[key]; ok {
		return v
	}
	base, perMin, full := rateOf(key)
	return math.Min(full, base+perMin*(b.At-b.Start)/60)
}

// room: còn được tăng bao nhiêu (nhỏ hơn giữa hạn mức phút và hạn mức ngày).
func (b *guardBank) room(field string) float64 {
	n := b.leftOf(field)
	if counterRules[field].day > 0 {
		n = math.Min(n, b.leftOf(field+dayKey))
	}
	return math.Floor(math.Max(0, n))
}

func (b *guardBank) spend(field string, n float64) {
	if n <= 0 {
		return
	}
	if b.Left == nil {
		b.Left = map[string]float64{}
	}
	b.Left[field] = b.leftOf(field) - n
	if counterRules[field].day > 0 {
		b.Left[field+dayKey] = b.leftOf(field+dayKey) - n
	}
}

type violation struct {
	Field string  `json:"field"`
	Old   float64 `json:"old"`
	Sent  any     `json:"sent"`
	Kept  float64 `json:"kept"`
}

// guardProfile trả về hồ sơ đã kiểm tra (có thể đã cắt) và danh sách vi phạm; trừ hạn mức đã dùng vào bank.
func guardProfile(old, sent map[string]any, bank *guardBank, now time.Time, gm bool) (map[string]any, []violation) {
	out := make(map[string]any, len(sent))
	for k, v := range sent {
		out[k] = v
	}
	if gm {
		return out, nil
	}
	bank.tick(now)
	var vs []violation
	blocks, paid := guardBlocks(old, sent, bank)
	if v, ok := sent["ext_blocks"]; ok || old["ext_blocks"] != nil {
		if arr, _ := v.([]any); ok && len(arr) != len(blocks) {
			vs = append(vs, violation{Field: "ext_blocks", Sent: v, Kept: float64(len(blocks))})
		}
		out["ext_blocks"] = blocks
	}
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
		floor := prev // mốc tính phần tăng: vừa mua khối ô thì phải thấp hơn đúng giá khối
		if field == "coins" {
			floor -= paid
		}
		v, ok := num(raw)
		kept := v
		switch {
		case !ok || v < 0 || v != math.Trunc(v):
			kept = math.Max(0, floor)
		case rule.noGain && v > prev:
			kept = prev
		case !rule.noGain && v > floor:
			kept = math.Max(0, math.Min(v, floor+bank.room(field)))
			bank.spend(field, kept-floor)
		case rule.twoWay && v < prev:
			kept = math.Max(0, math.Max(v, prev-bank.room(field)))
			bank.spend(field, prev-kept)
		}
		kept = math.Min(kept, rule.max)
		if kept != v || !ok {
			vs = append(vs, violation{Field: field, Old: prev, Sent: raw, Kept: kept})
		}
		out[field] = int64(kept)
	}
	vs = append(vs, guardItems(old, sent, out, bank)...)
	return out, vs
}

// guardBlocks: khối ô mở rộng (bảng Alt) game tự trừ 💧 rồi gửi lên. Khối mới phải trả được giá (💧 đang có + hạn mức còn lại);
// khối đã mở thì không mất. Trả danh sách khối giữ lại và số 💧 phải trả.
func guardBlocks(old, sent map[string]any, bank *guardBank) ([]any, float64) {
	have, out := map[float64]bool{}, []any{}
	prev, _ := old["ext_blocks"].([]any)
	for _, v := range prev {
		if n, ok := num(v); ok && !have[n] {
			have[n] = true
			out = append(out, v)
		}
	}
	coins, ok := num(old["coins"])
	if !ok {
		coins = counterRules["coins"].def
	}
	paid := 0.0
	arr, _ := sent["ext_blocks"].([]any)
	for _, v := range arr {
		n, ok := num(v)
		if !ok || n < 0 || n >= extMax || n != math.Trunc(n) || have[n] || coins+bank.room("coins") < paid+extPrice {
			continue
		}
		have[n] = true
		out = append(out, v)
		paid += extPrice
	}
	return out, paid
}

// Đồ do server giữ (Siêu Thị / Chợ: shop.go, market.go) — game gửi hồ sơ lên không thêm được đồ:
//
//	owned : luôn giữ bản của server (game không thêm / bớt được đồ trang trí)
//	stock : chỉ giảm (dùng trong trận, xoá); riêng món rơi dưới sàn (floorBag) được tăng ít — hạn mức stockBase + stockPerMin mỗi phút
//	equip : chỉ mặc được món đang có (owned); món không có -> bỏ mặc
const (
	stockBase   = 6
	stockPerMin = 3
)

// floorBag: món túi đồ nhặt được dưới sàn trong trận (engine.gd FLOOR_BAG, world_sim.gd _gain_bag) — chỉ các món này được tăng từ phía game.
var floorBag = map[string]bool{"scanner": true, "dart": true, "spring": true}

// serverStock: mã túi chỉ server đổi (game gửi hồ sơ lên không tăng / giảm được) — thẻ hội (guild.go), hạt giống (event_games.go).
var serverStock = map[string]bool{cardGuildCap: true, cardGuildName: true, starSeed: true, eggHammer: true,
	"ring_heart": true, "ring_rainbow": true, "ring_rose": true} // nhẫn cặp đôi (couple.go)

func guardItems(old, sent, out map[string]any, bank *guardBank) []violation {
	var vs []violation
	oldOwned, _ := old["owned"].([]any)
	if oldOwned == nil {
		oldOwned = []any{}
	}
	have := map[string]bool{}
	for _, v := range oldOwned {
		if s, ok := v.(string); ok {
			have[s] = true
		}
	}
	if arr, ok := sent["owned"].([]any); ok {
		for _, v := range arr {
			if s, ok := v.(string); !ok || !have[s] {
				vs = append(vs, violation{Field: "owned", Sent: v})
				break
			}
		}
	}
	out["owned"] = oldOwned

	oldStock, _ := old["stock"].(map[string]any)
	if st, ok := sent["stock"].(map[string]any); ok {
		kept := make(map[string]any, len(st))
		for k, raw := range st {
			prev, _ := num(oldStock[k])
			v, ok := num(raw)
			if !ok || v < 0 || v != math.Trunc(v) {
				v = prev
			}
			if serverStock[k] {
				v = prev // thẻ hội: chỉ server thêm / bớt (mua ở Siêu Thị, dùng ở guild.go)
			} else if v > prev {
				can := prev
				if floorBag[k] {
					can = math.Min(v, prev+bank.room("stock."+k))
					bank.spend("stock."+k, can-prev)
				}
				if can != v {
					vs = append(vs, violation{Field: "stock." + k, Old: prev, Sent: raw, Kept: can})
				}
				v = can
			}
			kept[k] = int64(v)
		}
		for k := range serverStock { // máy gửi thiếu mã thẻ hội: vẫn giữ số của server
			if _, sentIt := st[k]; !sentIt && oldStock[k] != nil {
				kept[k] = oldStock[k]
			}
		}
		out["stock"] = kept
	} else if _, present := sent["stock"]; present || oldStock != nil {
		out["stock"] = oldStock
	}

	if eq, ok := sent["equip"].(map[string]any); ok {
		kept := make(map[string]any, len(eq))
		for k, v := range eq {
			if s, ok := v.(string); v != nil && (!ok || (s != "" && !have[s])) {
				vs = append(vs, violation{Field: "equip." + k, Sent: v})
				kept[k] = nil
				continue
			}
			kept[k] = v
		}
		out["equip"] = kept
	}
	return vs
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
