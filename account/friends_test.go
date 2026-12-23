package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Bạn bè (friends.go) với Postgres thật — cần TEST_DATABASE_URL như economy_test.go.

type friendsView struct {
	Friends  []friendRow `json:"friends"`
	Incoming []friendRow `json:"incoming"`
	Outgoing []friendRow `json:"outgoing"`
}

// call gọi một handler bạn bè như client gọi, trả mã HTTP + thân JSON đã giải mã.
func callFriend(t *testing.T, s *server, h handlerFunc, method, path string, id int64, body any) (int, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	var r *http.Request
	if body == nil {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, jsonBody(body))
	}
	r.Header.Set("Authorization", "Bearer "+accessTok(t, s, id))
	if err := h(w, r); err != nil {
		ae, ok := err.(*apiError)
		if !ok {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return ae.Status, map[string]any{"code": ae.Code}
	}
	out := map[string]any{}
	if w.Body.Len() > 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &out)
	}
	return w.Code, out
}

func friendsOf(t *testing.T, s *server, id int64) friendsView {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/v1/friends", nil)
	r.Header.Set("Authorization", "Bearer "+accessTok(t, s, id))
	if err := s.handleFriends(w, r); err != nil {
		t.Fatal(err)
	}
	var v friendsView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestFriendRequestAccept(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{})
	b := newAcc(t, s, map[string]any{})

	if _, got := callFriend(t, s, s.handleFriendAdd, "POST", "/v1/friends/add", a.ID, map[string]any{"id": b.ID}); got["state"] != "requested" {
		t.Fatalf("mời kết bạn: %v", got)
	}
	if v := friendsOf(t, s, a.ID); len(v.Outgoing) != 1 || v.Outgoing[0].ID != b.ID || len(v.Friends) != 0 {
		t.Fatalf("bên mời phải thấy lời mời đã gửi: %+v", v)
	}
	if v := friendsOf(t, s, b.ID); len(v.Incoming) != 1 || v.Incoming[0].ID != a.ID {
		t.Fatalf("bên nhận phải thấy lời mời: %+v", v)
	}
	// mời lại người đã mời: vẫn chỉ một lời mời, không lỗi
	if code, _ := callFriend(t, s, s.handleFriendAdd, "POST", "/v1/friends/add", a.ID, map[string]any{"id": b.ID}); code != http.StatusOK {
		t.Fatalf("mời lại: %d", code)
	}
	if v := friendsOf(t, s, b.ID); len(v.Incoming) != 1 {
		t.Fatalf("mời lại không được nhân đôi: %+v", v)
	}

	if _, got := callFriend(t, s, s.handleFriendAnswer, "POST", "/v1/friends/answer", b.ID, map[string]any{"id": a.ID, "ok": true}); got["ok"] != true {
		t.Fatalf("nhận lời mời: %v", got)
	}
	for _, id := range []int64{a.ID, b.ID} {
		v := friendsOf(t, s, id)
		if len(v.Friends) != 1 || len(v.Incoming) != 0 || len(v.Outgoing) != 0 {
			t.Fatalf("sau khi nhận lời mời, cả hai phải là bạn: id=%d %+v", id, v)
		}
		if v.Friends[0].Name == "" {
			t.Fatalf("thiếu tên hiển thị: %+v", v)
		}
	}
	// đã là bạn thì không mời lại được
	if _, got := callFriend(t, s, s.handleFriendAdd, "POST", "/v1/friends/add", a.ID, map[string]any{"id": b.ID}); got["code"] != "friend_dup" {
		t.Fatalf("muốn friend_dup, được %v", got)
	}

	// xoá bạn: cả hai bên mất nhau
	callFriend(t, s, s.handleFriendRemove, "POST", "/v1/friends/remove", a.ID, map[string]any{"id": b.ID})
	for _, id := range []int64{a.ID, b.ID} {
		if v := friendsOf(t, s, id); len(v.Friends) != 0 {
			t.Fatalf("xoá bạn phải xoá cả hai chiều: id=%d %+v", id, v)
		}
	}
}

func TestFriendAddBothWays(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{})
	b := newAcc(t, s, map[string]any{})
	callFriend(t, s, s.handleFriendAdd, "POST", "/v1/friends/add", a.ID, map[string]any{"id": b.ID})
	// b cũng bấm kết bạn với a -> thành bạn luôn, không phải chờ ai nhận
	if _, got := callFriend(t, s, s.handleFriendAdd, "POST", "/v1/friends/add", b.ID, map[string]any{"id": a.ID}); got["state"] != "friends" {
		t.Fatalf("hai bên cùng mời phải thành bạn ngay: %v", got)
	}
	if v := friendsOf(t, s, a.ID); len(v.Friends) != 1 || len(v.Outgoing) != 0 {
		t.Fatalf("%+v", v)
	}
}

func TestFriendDecline(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{})
	b := newAcc(t, s, map[string]any{})
	callFriend(t, s, s.handleFriendAdd, "POST", "/v1/friends/add", a.ID, map[string]any{"id": b.ID})
	if _, got := callFriend(t, s, s.handleFriendAnswer, "POST", "/v1/friends/answer", b.ID, map[string]any{"id": a.ID, "ok": false}); got["ok"] != false {
		t.Fatalf("từ chối: %v", got)
	}
	if v := friendsOf(t, s, b.ID); len(v.Friends) != 0 || len(v.Incoming) != 0 {
		t.Fatalf("từ chối phải bỏ lời mời: %+v", v)
	}
	if v := friendsOf(t, s, a.ID); len(v.Outgoing) != 0 {
		t.Fatalf("bên mời cũng không còn lời mời treo: %+v", v)
	}
	// trả lời khi không có lời mời nào
	if _, got := callFriend(t, s, s.handleFriendAnswer, "POST", "/v1/friends/answer", b.ID, map[string]any{"id": a.ID, "ok": true}); got["code"] != "no_request" {
		t.Fatalf("muốn no_request, được %v", got)
	}
}

func TestFriendBadTarget(t *testing.T) {
	s := testDB(t)
	a := newAcc(t, s, map[string]any{})
	if _, got := callFriend(t, s, s.handleFriendAdd, "POST", "/v1/friends/add", a.ID, map[string]any{"id": a.ID}); got["code"] != "friend_self" {
		t.Fatalf("tự kết bạn với mình: %v", got)
	}
	if _, got := callFriend(t, s, s.handleFriendAdd, "POST", "/v1/friends/add", a.ID, map[string]any{"id": 999999}); got["code"] != "friend_none" {
		t.Fatalf("id không có: %v", got)
	}
}

// Mời lặp lại không làm máy người kia báo liên tục; người GỬI đã đủ bạn thì người nhận không bấm đồng ý thêm được.
func TestFriendLimits(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	a, b := newAcc(t, s, map[string]any{}), newAcc(t, s, map[string]any{})
	conn, err := s.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+notifyChannel); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		callFriend(t, s, s.handleFriendAdd, "POST", "/v1/friends/add", a.ID, map[string]any{"id": b.ID})
	}
	n := 0
	for {
		c, stop := context.WithTimeout(ctx, 300*time.Millisecond)
		_, err := conn.Conn().WaitForNotification(c)
		stop()
		if err != nil {
			break
		}
		n++
	}
	if n != 1 {
		t.Fatalf("mời 5 lần báo %d lần", n)
	}
	if _, err := s.db.Exec(ctx, `WITH x AS (INSERT INTO accounts(username, password_hash) SELECT 'ban'||g, 'x' FROM generate_series(1,$2::int) g RETURNING id)
		INSERT INTO friends(account_id, friend_id) SELECT $1, id FROM x`, a.ID, maxFriends); err != nil {
		t.Fatal(err)
	}
	if st, out := callFriend(t, s, s.handleFriendAnswer, "POST", "/v1/friends/answer", b.ID, map[string]any{"id": a.ID, "ok": true}); st == 200 {
		t.Fatalf("vượt %d bạn: %v", maxFriends, out)
	}
	s.nagRL = newRateLimiter(10, 2)
	last := 0
	for i := 0; i < 3; i++ {
		last, _ = callFriend(t, s, s.handleFriendAdd, "POST", "/v1/friends/add", b.ID, map[string]any{"id": a.ID})
	}
	if last != 429 {
		t.Fatalf("mời dồn dập không bị chặn: %d", last)
	}
}
