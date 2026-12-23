package main

import (
	"context"
	"testing"
	"time"
)

func lastOf(msgs []map[string]any, typ string) map[string]any {
	var out map[string]any
	for _, m := range msgs {
		if m["t"] == typ {
			out = m
		}
	}
	return out
}

// Tán gẫu riêng tới đúng người thật, người gửi nhận bản "echo"; người thứ ba không thấy; người không online -> lỗi.
func TestWhisper(t *testing.T) {
	h := NewHub(1)
	a, b, c := NewSession(1, "An"), NewSession(2, "Binh"), NewSession(3, "Chi")
	for _, s := range []*Session{a, b, c} {
		h.Connect(s)
		drain(s)
	}
	now := time.Now()
	if err := h.Whisper(a, 2, "chào Bình", now); err != nil {
		t.Fatal(err)
	}
	if m := lastOf(drain(b), "whisper"); m == nil || m["from"] != float64(1) || m["text"] != "chào Bình" || m["name"] != "An" {
		t.Fatalf("B không nhận tin riêng: %v", m)
	}
	if m := lastOf(drain(a), "whisper"); m == nil || m["echo"] != true || m["to"] != float64(2) {
		t.Fatalf("A không nhận echo: %v", m)
	}
	if len(drain(c)) != 0 {
		t.Fatal("tin riêng lọt sang C")
	}
	if err := h.Whisper(a, 2, "nhanh quá", now.Add(100*time.Millisecond)); err != errChatFast {
		t.Fatalf("muốn chat_too_fast, được %v", err)
	}
	if err := h.Whisper(a, 99, "ai đó", now.Add(2*time.Second)); err != errOffline {
		t.Fatalf("muốn offline, được %v", err)
	}
	if err := h.Whisper(a, 1, "chính mình", now.Add(4*time.Second)); err != errSelf {
		t.Fatalf("muốn self, được %v", err)
	}
}

// Mời -> người được mời nhận trade_invite (hộp thoại) -> chấp nhận -> bày đồ -> khoá -> chờ -> xác nhận -> chốt 1 lần.
func TestTradeFlow(t *testing.T) {
	h := NewHub(1)
	a, b, c := NewSession(1, "An"), NewSession(2, "Binh"), NewSession(3, "Chi")
	for _, s := range []*Session{a, b, c} {
		h.Connect(s)
		drain(s)
	}
	settled := make(chan [2]TradeOffer, 1)
	r := NewTradeRelay(h, func(_ context.Context, tid string, x, y int64, gx, gy TradeOffer) error {
		if len(tid) != 32 {
			t.Errorf("thiếu mã phiên: %q", tid)
		}
		if x != 1 || y != 2 {
			t.Errorf("chốt sai người: %d %d", x, y)
		}
		settled <- [2]TradeOffer{gx, gy}
		return nil
	})
	clock := time.Now()
	r.now = func() time.Time { return clock }

	if err := r.Invite(a, 2); err != nil {
		t.Fatal(err)
	}
	if m := lastOf(drain(b), "trade_invite"); m == nil || m["from"] != float64(1) || m["name"] != "An" {
		t.Fatalf("người được mời không nhận lời mời: %v", m)
	}
	if lastOf(drain(a), "trade_wait") == nil {
		t.Fatal("người mời không nhận trade_wait")
	}
	if err := r.Invite(c, 2); err != errBusy {
		t.Fatalf("B đang bận mà vẫn mời được: %v", err)
	}
	if err := r.Offer(a, TradeOffer{Xu: 5}); err != errNoTrade {
		t.Fatalf("chưa chấp nhận mà đã bày được đồ: %v", err)
	}
	if err := r.Answer(a, true); err != errNoTrade {
		t.Fatal("người mời không được tự chấp nhận")
	}
	if err := r.Answer(b, true); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Session{a, b} {
		if lastOf(drain(s), "trade_open") == nil {
			t.Fatalf("%s không nhận trade_open", s.Name)
		}
	}

	if err := r.Offer(a, TradeOffer{Items: []TradeGood{{K: "own", ID: "hat_samurai", N: 1}}, Xu: 50}); err != nil {
		t.Fatal(err)
	}
	if m := lastOf(drain(b), "trade_state"); m == nil || len(m["theirs"].(map[string]any)["items"].([]any)) != 1 {
		t.Fatalf("B không thấy đồ A bày: %v", m)
	}
	if err := r.Offer(b, TradeOffer{Items: []TradeGood{{K: "stock", ID: "needle", N: 3}}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Offer(b, TradeOffer{Items: []TradeGood{{K: "own", ID: "x", N: 2}}}); err != errBadOffer {
		t.Fatalf("đồ trang trí số lượng 2 phải bị từ chối: %v", err)
	}
	r.Lock(a)
	r.Lock(b)
	if err := r.Confirm(a); err != errNotYet {
		t.Fatalf("chưa hết thời gian chờ mà xác nhận được: %v", err)
	}
	// đổi đồ khi đã khoá -> mở khoá cả hai
	r.Offer(b, TradeOffer{Items: []TradeGood{{K: "stock", ID: "needle", N: 2}}})
	drain(a)
	if m := lastOf(drain(b), "trade_state"); m["locked"].([]any)[0] != false || m["locked"].([]any)[1] != false {
		t.Fatalf("đổi đồ mà chưa mở khoá: %v", m)
	}
	r.Lock(a)
	r.Lock(b)
	clock = clock.Add(tradeConfirmWait + time.Millisecond)
	if err := r.Confirm(a); err != nil {
		t.Fatal(err)
	}
	if err := r.Confirm(b); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-settled:
		if got[0].Xu != 50 || got[1].Items[0].N != 2 {
			t.Fatalf("chốt sai nội dung: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("không gọi chốt giao dịch")
	}
	time.Sleep(50 * time.Millisecond)
	for _, s := range []*Session{a, b} {
		if m := lastOf(drain(s), "trade_end"); m == nil || m["reason"] != "done" {
			t.Fatalf("%s không nhận trade_end done: %v", s.Name, m)
		}
	}
	if err := r.Invite(a, 2); err != nil { // xong phiên: mời lại được
		t.Fatal(err)
	}
}

// Từ chối / rời mạng / hết hạn: bên kia nhận trade_end và hết bận.
func TestTradeEndings(t *testing.T) {
	h := NewHub(1)
	a, b := NewSession(1, "An"), NewSession(2, "Binh")
	h.Connect(a)
	h.Connect(b)
	r := NewTradeRelay(h, func(context.Context, string, int64, int64, TradeOffer, TradeOffer) error { return nil })
	clock := time.Now()
	r.now = func() time.Time { return clock }

	r.Invite(a, 2)
	drain(a)
	r.Answer(b, false)
	if m := lastOf(drain(a), "trade_end"); m == nil || m["reason"] != "declined" {
		t.Fatalf("người mời không biết bị từ chối: %v", m)
	}

	clock = clock.Add(tradeInviteGap)
	r.Invite(a, 2)
	r.Answer(b, true)
	drain(a)
	r.Leave(b)
	if m := lastOf(drain(a), "trade_end"); m == nil || m["reason"] != "left" {
		t.Fatalf("không báo bên kia rời: %v", m)
	}

	clock = clock.Add(tradeInviteGap)
	r.Invite(a, 2)
	drain(b)
	clock = clock.Add(tradeInviteTTL + time.Second)
	r.Sweep()
	if m := lastOf(drain(b), "trade_end"); m == nil || m["reason"] != "timeout" {
		t.Fatalf("lời mời không hết hạn: %v", m)
	}
	if err := r.Invite(b, 1); err != nil {
		t.Fatalf("hết hạn rồi mà vẫn bận: %v", err)
	}
}

// Mã món của Siêu Thị có chữ hoa và dài (obomb_Bomb005, blur_Blur_LittleMermaid01, A02_10_0001): phải bày lên bàn được.
// Trước đây dùng idPattern của phòng (chỉ chữ thường) nên 99% món bị trả về bad_offer và bên kia không thấy gì.
func TestTradeOfferItemIDs(t *testing.T) {
	h := NewHub(1)
	a, b := NewSession(1, "An"), NewSession(2, "Binh")
	h.Connect(a)
	h.Connect(b)
	r := NewTradeRelay(h, func(context.Context, string, int64, int64, TradeOffer, TradeOffer) error { return nil })
	r.Invite(a, 2)
	r.Answer(b, true)
	drain(a)
	drain(b)
	for _, id := range []string{"obomb_Bomb005", "blur_Blur_LittleMermaid01", "A02_10_0001", "hat_samurai"} {
		if err := r.Offer(a, TradeOffer{Items: []TradeGood{{K: "own", ID: id, N: 1}}}); err != nil {
			t.Fatalf("mã %q bị từ chối: %v", id, err)
		}
		m := lastOf(drain(b), "trade_state")
		if m == nil || len(m["theirs"].(map[string]any)["items"].([]any)) != 1 {
			t.Fatalf("bên kia không thấy món %q: %v", id, m)
		}
	}
	for _, id := range []string{"", "a b", "hat/../x", "obomb_Bomb005!", "ààààà", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"} {
		if err := r.Offer(a, TradeOffer{Items: []TradeGood{{K: "own", ID: id, N: 1}}}); err != errBadOffer {
			t.Fatalf("mã hỏng %q phải bị từ chối, được %v", id, err)
		}
	}
}

// Bỏ khoá / bỏ xác nhận: cả hai bên mở khoá lại, đồng hồ chờ đặt lại; đang chốt thì không bỏ được.
func TestTradeUnlock(t *testing.T) {
	h := NewHub(1)
	a, b := NewSession(1, "An"), NewSession(2, "Binh")
	h.Connect(a)
	h.Connect(b)
	settle := make(chan struct{})
	r := NewTradeRelay(h, func(context.Context, string, int64, int64, TradeOffer, TradeOffer) error {
		<-settle // giữ phiên ở trạng thái đang chốt
		return nil
	})
	clock := time.Now()
	r.now = func() time.Time { return clock }
	r.Invite(a, 2)
	r.Answer(b, true)
	r.Offer(a, TradeOffer{Xu: 10})
	r.Lock(a)
	r.Lock(b)
	drain(a)
	if err := r.Unlock(b); err != nil {
		t.Fatal(err)
	}
	m := lastOf(drain(a), "trade_state")
	if m == nil || m["locked"].([]any)[0] != false || m["locked"].([]any)[1] != false || m["wait"].(float64) != 0 {
		t.Fatalf("bỏ khoá chưa mở khoá cả hai: %v", m)
	}
	// khoá lại, A xác nhận rồi đổi ý: bỏ xác nhận
	r.Lock(a)
	r.Lock(b)
	clock = clock.Add(tradeConfirmWait + time.Millisecond)
	if err := r.Confirm(a); err != nil {
		t.Fatal(err)
	}
	drain(b)
	if err := r.Unlock(a); err != nil {
		t.Fatal(err)
	}
	m = lastOf(drain(b), "trade_state")
	if m == nil || m["confirmed"].([]any)[1] != false || m["locked"].([]any)[1] != false {
		t.Fatalf("bỏ xác nhận không về trạng thái chưa khoá: %v", m)
	}
	// cả hai xác nhận -> đang chốt -> không bỏ, không huỷ được nữa
	r.Lock(a)
	r.Lock(b)
	clock = clock.Add(tradeConfirmWait + time.Millisecond)
	r.Confirm(a)
	r.Confirm(b)
	time.Sleep(50 * time.Millisecond)
	if err := r.Unlock(a); err != errNoTrade {
		t.Fatalf("đang chốt mà bỏ xác nhận được: %v", err)
	}
	close(settle)
	time.Sleep(50 * time.Millisecond)
	if m := lastOf(drain(a), "trade_end"); m == nil || m["reason"] != "done" {
		t.Fatalf("không kết thúc sau khi chốt: %v", m)
	}
}

// Mời dồn dập: phải chờ tradeInviteGap giữa 2 lời mời (người bị mời huỷ xong vẫn không bị mời lại ngay).
func TestTradeInviteFlood(t *testing.T) {
	h := NewHub(1)
	a, b := NewSession(1, "An"), NewSession(2, "Binh")
	h.Connect(a)
	h.Connect(b)
	r := NewTradeRelay(h, func(context.Context, string, int64, int64, TradeOffer, TradeOffer) error { return nil })
	clock := time.Now()
	r.now = func() time.Time { return clock }
	if err := r.Invite(a, 2); err != nil {
		t.Fatal(err)
	}
	r.Answer(b, false)
	if err := r.Invite(a, 2); err != errInviteFast {
		t.Fatalf("mời lại ngay phải bị chặn: %v", err)
	}
	clock = clock.Add(tradeInviteGap)
	if err := r.Invite(a, 2); err != nil {
		t.Fatalf("chờ đủ lâu mà vẫn bị chặn: %v", err)
	}
}
