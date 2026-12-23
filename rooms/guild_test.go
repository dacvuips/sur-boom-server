package main

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// fakeGuild: server tài khoản giả — hội gồm id 1, 2, 3; id 9 không ở hội nào.
type fakeGuild struct {
	mu     sync.Mutex
	chats  []string
	points []map[int64]int
	mids   []string
}

func (f *fakeGuild) Chat(_ context.Context, id int64, text string) ([]int64, json.RawMessage, error) {
	if id == 9 {
		return nil, nil, codeErr("no_guild")
	}
	f.mu.Lock()
	f.chats = append(f.chats, text)
	f.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"t": "gchat", "id": id, "name": "A", "text": text, "at": 1.5})
	return []int64{1, 2, 3}, b, nil
}

func (f *fakeGuild) Points(_ context.Context, mid string, pts map[int64]int) error {
	f.mu.Lock()
	f.mids = append(f.mids, mid)
	f.points = append(f.points, pts)
	f.mu.Unlock()
	return nil
}

func TestGuildChatRelay(t *testing.T) {
	h := NewHub(1)
	fg := &fakeGuild{}
	s := &server{hub: h, guild: fg}
	a, b, c, x := NewSession(1, "A"), NewSession(2, "B"), NewSession(4, "C"), NewSession(9, "X")
	for _, ss := range []*Session{a, b, c, x} {
		h.Connect(ss)
		drain(ss)
	}
	now := time.Now()
	if err := s.guildChat(a, "  Chào cả hội!  ", now); err != nil {
		t.Fatal(err)
	}
	for _, ss := range []*Session{a, b} { // thành viên online, kể cả người gửi
		if got := drain(ss); len(got) != 1 || got[0]["t"] != "gchat" || got[0]["text"] != "Chào cả hội!" {
			t.Fatalf("thành viên %d phải nhận chat hội: %v", ss.ID, got)
		}
	}
	if got := drain(c); len(got) != 0 {
		t.Fatalf("người ngoài hội nhận chat hội: %v", got)
	}
	if err := s.guildChat(a, "nhanh quá", now.Add(300*time.Millisecond)); err != errChatFast {
		t.Fatalf("1 tin / giây: %v", err)
	}
	if err := s.guildChat(a, "   ", now.Add(2*time.Second)); err == nil || err.Error() != "empty" {
		t.Fatalf("tin rỗng: %v", err)
	}
	long := ""
	for i := 0; i < guildChatMax+1; i++ {
		long += "a"
	}
	if err := s.guildChat(a, long, now.Add(3*time.Second)); err == nil || err.Error() != "too_long" {
		t.Fatalf("tin dài: %v", err)
	}
	if err := s.guildChat(x, "chào", now); err == nil || err.Error() != "no_guild" {
		t.Fatalf("ngoài hội: %v", err)
	}
	if len(fg.chats) != 1 {
		t.Fatalf("chỉ tin hợp lệ tới server tài khoản: %v", fg.chats)
	}

	// tin hội từ pg_notify (account/guild.go): "to": -1 + "tos"
	m := NewMarketRelay(h)
	m.Sub(c)
	m.Deliver(`{"to":-1,"tos":[2,4],"msg":{"t":"guild","ev":"join","name":"An"}}`)
	for _, ss := range []*Session{b, c} {
		if got := drain(ss); len(got) != 1 || got[0]["ev"] != "join" {
			t.Fatalf("%d phải nhận tin hội: %v", ss.ID, got)
		}
	}
	if got := drain(a); len(got) != 0 {
		t.Fatalf("tin hội lọt sang người khác: %v", got)
	}
}

// Hết trận matchd: +1 điểm hội mỗi người còn trong phòng, thắng +3; một mình đánh máy thì không cộng.
func TestGuildMatchPoints(t *testing.T) {
	h := NewHub(1)
	fg := &fakeGuild{}
	done := make(chan struct{}, 4)
	h.matchOver = func(mid string, pts map[int64]int) {
		fg.Points(context.Background(), mid, pts)
		done <- struct{}{}
	}
	h.SetEngine(&fakeEngine{})
	a, b := NewSession(1, "A"), NewSession(2, "B")
	h.Connect(a)
	h.Connect(b)
	code, _ := h.CreateRoom(a, "r", "normal", "beach_1", 4)
	h.JoinRoom(b, code)
	if err := h.StartMatch(a); err != nil {
		t.Fatal(err)
	}
	mid := h.rooms[code].mid
	h.EngineOver(mid, []int{1}) // chỗ 1 = B thắng
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("không gọi cộng điểm hội")
	}
	if p := fg.points[0]; p[1] != guildPtsPlay || p[2] != guildPtsWin || fg.mids[0] != mid+"@"+runNonce {
		t.Fatalf("điểm hội: %v %v", fg.mids, fg.points)
	}

	// một mình trong phòng: không cộng
	h.LeaveRoom(b)
	if err := h.StartMatch(a); err != nil {
		t.Fatal(err)
	}
	h.EngineOver(h.rooms[code].mid, []int{0})
	select {
	case <-done:
		t.Fatal("một người không được cộng điểm hội")
	case <-time.After(200 * time.Millisecond):
	}
}
