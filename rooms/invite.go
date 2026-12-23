package main

// Mời bạn vào phòng mình đang đứng (khung Bạn Bè trong game → nút MỜI).
//
//	client -> rooms : {"t":"room_invite","to":ID}        người mời phải đang ở trong một phòng chưa vào trận
//	                  {"t":"room_invite_answer","ok":b}  người được mời trả lời
//	rooms -> client : {"t":"room_invite","from":ID,"name","code","title","mode","count","max"}   (người được mời)
//	                  {"t":"room_invite_wait","to":ID,"name"}                                     (người mời)
//	                  {"t":"room_invite_end","to":ID,"name","reason"}                             (người mời)
//	                  reason: joined | refused | timeout | gone (người được mời ngắt kết nối) |
//	                          full | playing | not_found (phòng đổi trạng thái trong lúc chờ)
//
// Người được mời bấm Đồng ý thì SERVER tự cho vào phòng (không để máy tự gọi room_join: trong lúc chờ phòng có
// thể đã đầy / đã vào trận, và như vậy máy không cần biết mã phòng nào là hợp lệ).
// Mỗi người chỉ có một lời mời đang chờ; mời dồn dập bị chặn như lời mời giao dịch (roomInviteGap).

import (
	"sync"
	"time"
)

const (
	roomInviteTTL = 30 * time.Second
	roomInviteGap = 3 * time.Second
)

var (
	errNoInvite    codeErr = "no_invite"
	errInviteBusy  codeErr = "invite_busy"
	errTargetBusy  codeErr = "target_in_room"
	errInviteSelf  codeErr = "invite_self"
	errInviteSpeed codeErr = "invite_too_fast"
)

type roomInvite struct {
	from *Session
	to   *Session
	code string
	at   time.Time
}

// InviteRelay giữ các lời mời vào phòng đang chờ trả lời (khoá theo người ĐƯỢC mời).
type InviteRelay struct {
	hub  *Hub
	mu   sync.Mutex
	pend map[*Session]*roomInvite
	now  func() time.Time
}

func NewInviteRelay(h *Hub) *InviteRelay {
	return &InviteRelay{hub: h, pend: map[*Session]*roomInvite{}, now: time.Now}
}

func (r *InviteRelay) Dispatch(s *Session, typ string, m inMsg) (bool, error) {
	switch typ {
	case "room_invite":
		return true, r.Invite(s, m.To)
	case "room_invite_answer":
		return true, r.Answer(s, m.OK)
	}
	return false, nil
}

// sweepLocked bỏ các lời mời quá hạn (báo cho người mời biết là hết giờ).
func (r *InviteRelay) sweepLocked() {
	now := r.now()
	for to, inv := range r.pend {
		if now.Sub(inv.at) >= roomInviteTTL {
			delete(r.pend, to)
			r.hub.Send(inv.from, map[string]any{"t": "room_invite_end", "to": to.ID, "name": to.Name, "reason": "timeout"})
		}
	}
}

func (r *InviteRelay) Invite(s *Session, to int64) error {
	if to == s.ID {
		return errInviteSelf
	}
	room := r.hub.RoomBriefOf(s) // nil = mình đang ở sảnh, chưa có phòng để mời ai
	if room == nil {
		return errNotInRoom
	}
	if room["playing"] == true {
		return errPlaying
	}
	if room["count"].(int) >= room["max"].(int) {
		return errFull
	}
	o := r.hub.online(to)
	if o == nil {
		return errOffline
	}
	if r.hub.RoomBriefOf(o) != nil { // người kia đang ở phòng khác / đang trong trận
		return errTargetBusy
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweepLocked()
	if r.pend[o] != nil {
		return errInviteBusy
	}
	now := r.now()
	if !s.lastRoomInvite.IsZero() && now.Sub(s.lastRoomInvite) < roomInviteGap {
		return errInviteSpeed
	}
	s.lastRoomInvite = now
	code, _ := room["code"].(string)
	r.pend[o] = &roomInvite{from: s, to: o, code: code, at: now}
	msg := map[string]any{"t": "room_invite", "from": s.ID, "name": s.Name}
	for _, k := range []string{"code", "title", "mode", "count", "max"} {
		msg[k] = room[k]
	}
	r.hub.Send(o, msg)
	r.hub.Send(s, map[string]any{"t": "room_invite_wait", "to": o.ID, "name": o.Name})
	return nil
}

// Answer: người được mời bấm Đồng ý / Từ chối. Đồng ý thì server cho vào phòng ngay.
func (r *InviteRelay) Answer(s *Session, ok bool) error {
	r.mu.Lock()
	inv := r.pend[s]
	if inv == nil {
		r.mu.Unlock()
		return errNoInvite
	}
	delete(r.pend, s)
	r.mu.Unlock()

	if !ok {
		r.hub.Send(inv.from, map[string]any{"t": "room_invite_end", "to": s.ID, "name": s.Name, "reason": "refused"})
		return nil
	}
	err := r.hub.JoinRoom(s, inv.code)
	reason := "joined"
	if err != nil {
		reason = err.Error() // full / playing / not_found / in_room
	}
	r.hub.Send(inv.from, map[string]any{"t": "room_invite_end", "to": s.ID, "name": s.Name, "reason": reason})
	return err
}

// Leave: phiên ngắt kết nối -> bỏ lời mời liên quan (cả khi là người mời lẫn người được mời).
func (r *InviteRelay) Leave(s *Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if inv := r.pend[s]; inv != nil {
		delete(r.pend, s)
		r.hub.Send(inv.from, map[string]any{"t": "room_invite_end", "to": s.ID, "name": s.Name, "reason": "gone"})
	}
	for to, inv := range r.pend {
		if inv.from == s {
			delete(r.pend, to)
		}
	}
}

// Sweep: gọi định kỳ (main.go) để bỏ lời mời quá hạn.
func (r *InviteRelay) Sweep() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweepLocked()
}
