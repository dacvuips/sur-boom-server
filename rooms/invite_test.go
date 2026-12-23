package main

import (
	"testing"
	"time"
)

// dựng hub + 2 người, A tạo phòng; trả về hub, relay, A, B.
func inviteSetup(t *testing.T) (*InviteRelay, *Session, *Session, string) {
	t.Helper()
	h := NewHub(1)
	r := NewInviteRelay(h)
	a, b := NewSession(1, "An"), NewSession(2, "Binh")
	h.Connect(a)
	h.Connect(b)
	code, err := h.CreateRoom(a, "phòng của An", "classic", "map_one", 4)
	if err != nil {
		t.Fatal(err)
	}
	drain(a)
	drain(b)
	return r, a, b, code
}

func TestRoomInviteJoin(t *testing.T) {
	r, a, b, code := inviteSetup(t)
	if err := r.Invite(a, b.ID); err != nil {
		t.Fatal(err)
	}
	m := lastOf(drain(b), "room_invite")
	if m == nil || m["from"] != float64(a.ID) || m["name"] != "An" || m["code"] != code || m["title"] != "phòng của An" {
		t.Fatalf("B không nhận lời mời đúng: %v", m)
	}
	if w := lastOf(drain(a), "room_invite_wait"); w == nil || w["to"] != float64(b.ID) {
		t.Fatalf("A không thấy đang chờ trả lời: %v", w)
	}
	if err := r.Answer(b, true); err != nil {
		t.Fatal(err)
	}
	if b.Room == nil || b.Room.Code != code {
		t.Fatal("đồng ý rồi mà chưa vào phòng")
	}
	if e := lastOf(drain(a), "room_invite_end"); e == nil || e["reason"] != "joined" {
		t.Fatalf("A phải biết B đã vào: %v", e)
	}
	// trả lời khi không còn lời mời
	if err := r.Answer(b, true); err != errNoInvite {
		t.Fatalf("muốn no_invite, được %v", err)
	}
}

func TestRoomInviteRefuse(t *testing.T) {
	r, a, b, _ := inviteSetup(t)
	if err := r.Invite(a, b.ID); err != nil {
		t.Fatal(err)
	}
	drain(a)
	if err := r.Answer(b, false); err != nil {
		t.Fatal(err)
	}
	e := lastOf(drain(a), "room_invite_end")
	if e == nil || e["reason"] != "refused" || e["name"] != "Binh" {
		t.Fatalf("người mời phải thấy lời từ chối: %v", e)
	}
	if b.Room != nil {
		t.Fatal("từ chối mà vẫn vào phòng")
	}
}

func TestRoomInviteGuards(t *testing.T) {
	r, a, b, _ := inviteSetup(t)
	if err := r.Invite(a, a.ID); err != errInviteSelf {
		t.Fatalf("tự mời mình: %v", err)
	}
	if err := r.Invite(a, 99); err != errOffline {
		t.Fatalf("mời người không online: %v", err)
	}
	// người đang ở sảnh (chưa có phòng) thì không mời ai được
	if err := r.Invite(b, a.ID); err != errNotInRoom {
		t.Fatalf("đang ở sảnh mà mời được: %v", err)
	}
	if err := r.Invite(a, b.ID); err != nil {
		t.Fatal(err)
	}
	// mời dồn dập
	if err := r.Invite(a, b.ID); err != errInviteBusy {
		t.Fatalf("người kia đang có lời mời treo: %v", err)
	}
	r.Answer(b, false)
	if err := r.Invite(a, b.ID); err != errInviteSpeed {
		t.Fatalf("mời lại ngay: %v", err)
	}
	r.now = func() time.Time { return time.Now().Add(roomInviteGap + time.Second) }
	if err := r.Invite(a, b.ID); err != nil {
		t.Fatalf("mời lại sau %v: %v", roomInviteGap, err)
	}
	r.Answer(b, true)
	// B đã ở trong phòng: không mời vào phòng khác được nữa
	if err := r.Invite(a, b.ID); err != errTargetBusy {
		t.Fatalf("mời người đang ở phòng khác: %v", err)
	}
}

func TestRoomInviteTimeoutAndLeave(t *testing.T) {
	r, a, b, _ := inviteSetup(t)
	if err := r.Invite(a, b.ID); err != nil {
		t.Fatal(err)
	}
	drain(a)
	r.now = func() time.Time { return time.Now().Add(roomInviteTTL + time.Second) }
	r.Sweep()
	if e := lastOf(drain(a), "room_invite_end"); e == nil || e["reason"] != "timeout" {
		t.Fatalf("hết giờ phải báo người mời: %v", e)
	}
	if err := r.Answer(b, true); err != errNoInvite {
		t.Fatalf("lời mời đã hết giờ: %v", err)
	}

	// người được mời ngắt kết nối giữa chừng
	r.now = time.Now
	a.lastRoomInvite = time.Time{}
	if err := r.Invite(a, b.ID); err != nil {
		t.Fatal(err)
	}
	drain(a)
	r.Leave(b)
	if e := lastOf(drain(a), "room_invite_end"); e == nil || e["reason"] != "gone" {
		t.Fatalf("người được mời rớt mạng: %v", e)
	}
}

// phòng đã đầy / đã vào trận trong lúc chờ trả lời: không cho vào, báo đúng lý do.
func TestRoomInviteRoomFull(t *testing.T) {
	h := NewHub(1)
	r := NewInviteRelay(h)
	a, b, c := NewSession(1, "An"), NewSession(2, "Binh"), NewSession(3, "Chi")
	for _, s := range []*Session{a, b, c} {
		h.Connect(s)
	}
	code, err := h.CreateRoom(a, "phòng 2 người", "classic", "map_one", 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Invite(a, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.JoinRoom(c, code); err != nil { // người khác vào trước, phòng đầy
		t.Fatal(err)
	}
	drain(a)
	if err := r.Answer(b, true); err != errFull {
		t.Fatalf("muốn full, được %v", err)
	}
	if e := lastOf(drain(a), "room_invite_end"); e == nil || e["reason"] != "full" {
		t.Fatalf("người mời phải biết phòng đã đầy: %v", e)
	}
	if b.Room != nil {
		t.Fatal("phòng đầy mà vẫn vào được")
	}
}

// Không phải chủ phòng vẫn mời bạn vào phòng mình đang ở được.
func TestRoomInviteByMember(t *testing.T) {
	h := NewHub(1)
	r := NewInviteRelay(h)
	host, mem, out := NewSession(1, "An"), NewSession(2, "Binh"), NewSession(3, "Chi")
	for _, s := range []*Session{host, mem, out} {
		h.Connect(s)
	}
	code, err := h.CreateRoom(host, "phòng của An", "classic", "map_one", 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.JoinRoom(mem, code); err != nil {
		t.Fatal(err)
	}
	drain(host)
	drain(mem)
	drain(out)
	if err := r.Invite(mem, out.ID); err != nil { // Bình không phải chủ phòng
		t.Fatalf("thành viên thường phải mời được: %v", err)
	}
	if m := lastOf(drain(out), "room_invite"); m == nil || m["from"] != float64(mem.ID) || m["code"] != code {
		t.Fatalf("người được mời không nhận đúng lời mời: %v", m)
	}
	if err := r.Answer(out, true); err != nil {
		t.Fatal(err)
	}
	if out.Room == nil || out.Room.Code != code {
		t.Fatal("chưa vào được phòng do thành viên thường mời")
	}
	// người mời (không phải chủ phòng) được báo kết quả
	if e := lastOf(drain(mem), "room_invite_end"); e == nil || e["reason"] != "joined" {
		t.Fatalf("người mời phải nhận kết quả: %v", e)
	}
}
