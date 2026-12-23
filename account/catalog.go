package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

// Bảng giá Siêu Thị của server. Sinh từ game (scripts/shop.gd) bằng:
//   Godot_..._console.exe --headless --path ../bom-godot -s tools/export_shop_catalog.gd -- account/catalog.json
// Game chỉ HIỂN THỊ giá; mua / bán / đổi tiền luôn tính theo bảng này.

//go:embed catalog.json
var catalogJSON []byte

type catItem struct {
	ID       string
	Price    int64  // 💧
	Slot     string // mục Siêu Thị ("item" = vật phẩm dùng được)
	EquipKey string // khoá trong profile.equip (đồ trang trí); "" với vật phẩm
	StockKey string // mã trong profile.stock (vật phẩm); "" với đồ trang trí
}

func (it catItem) stock() bool { return it.StockKey != "" }

type catalog struct {
	XuDrops   int64   // 💧 cho 1 Xu
	XuPerCash int64   // Xu cho 1 Coin
	Topup     []int64 // gói nạp thử của GM (Coin)
	items     map[string]catItem
	byStock   map[string]catItem // mã túi -> món "item_<mã>"
}

var shopCatalog = mustCatalog(catalogJSON)

func mustCatalog(b []byte) *catalog {
	c, err := parseCatalog(b)
	if err != nil {
		panic(fmt.Sprintf("catalog.json: %v", err))
	}
	return c
}

func parseCatalog(b []byte) (*catalog, error) {
	var doc struct {
		XuDrops   int64                        `json:"xu_drops"`
		XuPerCash int64                        `json:"xu_per_cash"`
		Topup     []int64                      `json:"topup"`
		Items     map[string][]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	if doc.XuDrops <= 0 || doc.XuPerCash <= 0 || len(doc.Items) == 0 {
		return nil, fmt.Errorf("thiếu xu_drops / xu_per_cash / items")
	}
	c := &catalog{XuDrops: doc.XuDrops, XuPerCash: doc.XuPerCash, Topup: doc.Topup,
		items: make(map[string]catItem, len(doc.Items)), byStock: map[string]catItem{}}
	for id, row := range doc.Items {
		if len(row) != 4 {
			return nil, fmt.Errorf("%s: cần [giá, mục, khoá equip, mã túi]", id)
		}
		it := catItem{ID: id}
		if err := json.Unmarshal(row[0], &it.Price); err != nil || it.Price < 0 {
			return nil, fmt.Errorf("%s: giá sai", id)
		}
		json.Unmarshal(row[1], &it.Slot)
		json.Unmarshal(row[2], &it.EquipKey)
		json.Unmarshal(row[3], &it.StockKey)
		c.items[id] = it
		if it.StockKey != "" {
			c.byStock[it.StockKey] = it
		}
	}
	return c, nil
}

func (c *catalog) item(id string) (catItem, bool) {
	it, ok := c.items[id]
	return it, ok
}

// noTrade: vật phẩm event không bán ở Chợ / không giao dịch (tránh gom quà bằng nhiều tài khoản).
var noTrade = map[string]bool{starSeed: true, eggHammer: true, "ring_heart": true, "ring_rainbow": true, "ring_rose": true}

// goods: một món trong chợ / hộp thu. kind "own" -> id là mã Siêu Thị; "stock" -> id là mã túi.
func (c *catalog) goods(kind, id string) (catItem, bool) {
	switch kind {
	case "own":
		it, ok := c.items[id]
		return it, ok && !it.stock()
	case "stock":
		it, ok := c.byStock[id]
		return it, ok && !noTrade[id]
	}
	return catItem{}, false
}
