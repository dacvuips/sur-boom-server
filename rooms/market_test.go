package main

import (
	"testing"
)

// Tin chợ (pg_notify từ server tài khoản) tới đúng người: "to":0 -> người đang mở Chợ; "to":id -> riêng tài khoản đó.
func TestMarketRelayDelivery(t *testing.T) {
	h := NewHub(1)
	a, b, c := NewSession(1, "An"), NewSession(2, "Binh"), NewSession(3, "Chi")
	for _, s := range []*Session{a, b, c} {
		h.Connect(s)
	}
	drain(a)
	drain(b)
	drain(c)
	m := NewMarketRelay(h)
	m.Sub(a)
	m.Sub(b)

	m.Deliver(`{"to":0,"msg":{"t":"market","ev":"new","listing":{"id":7}}}`)
	for _, s := range []*Session{a, b} {
		if got := drain(s); len(got) != 1 || got[0]["ev"] != "new" {
			t.Fatalf("người mở chợ %d không nhận món mới: %v", s.ID, got)
		}
	}
	if got := drain(c); len(got) != 0 {
		t.Fatalf("người không mở chợ vẫn nhận: %v", got)
	}

	// số dư: chỉ chủ tài khoản, kể cả khi không mở Chợ
	m.Deliver(`{"to":3,"msg":{"t":"wallet","rev":5,"coins":10,"xu":2,"cash":0}}`)
	if got := drain(c); len(got) != 1 || got[0]["t"] != "wallet" || got[0]["rev"] != float64(5) {
		t.Fatalf("C không nhận số dư: %v", got)
	}
	if len(drain(a))+len(drain(b)) != 0 {
		t.Fatal("tin riêng lọt sang người khác")
	}

	// bỏ đăng ký / ngắt kết nối thì thôi nhận
	m.Unsub(a)
	h.Disconnect(b)
	m.Deliver(`{"to":0,"msg":{"t":"market","ev":"gone","id":7}}`)
	if len(drain(a)) != 0 {
		t.Fatal("đã đóng chợ vẫn nhận")
	}
	m.mu.Lock()
	n := len(m.subs)
	m.mu.Unlock()
	if n != 0 {
		t.Fatalf("phiên đã ngắt chưa bị bỏ khỏi danh sách: %d", n)
	}
	m.Deliver(`không phải json`) // bỏ qua, không panic
}
