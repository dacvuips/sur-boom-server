package main

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// fakeDir: hội 10 = {1 trưởng, 2, 3}, hội 20 = {4 trưởng, 5}, hội 30 = {6 trưởng}; 9 không có hội.
type fakeDir struct {
	mu sync.Mutex
	m  map[int64]guildWho
}

func (f *fakeDir) Who(_ context.Context, ids []int64) (map[int64]guildWho, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[int64]guildWho{}
	for _, id := range ids {
		if w, ok := f.m[id]; ok {
			out[id] = w
		}
	}
	return out, nil
}

type fakeWorldd struct {
	mu   sync.Mutex
	sent []map[string]any
}

func (f *fakeWorldd) Send(v any) error {
	b, _ := json.Marshal(v)
	m := map[string]any{}
	json.Unmarshal(b, &m)
	f.mu.Lock()
	f.sent = append(f.sent, m)
	f.mu.Unlock()
	return nil
}

func (f *fakeWorldd) last(typ string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.sent) - 1; i >= 0; i-- {
		if f.sent[i]["t"] == typ {
			return f.sent[i]
		}
	}
	return nil
}

type gvgRig struct {
	t   *testing.T
	r   *GvgRelay
	w   *WorldRelay
	eng *fakeWorldd
	dir *fakeDir
	s   map[int64]*Session
	at  time.Time
}

func newGvgRig(t *testing.T) *gvgRig {
	h := NewHub(1)
	w := NewWorldRelay(h)
	g := &gvgRig{t: t, w: w, eng: &fakeWorldd{}, s: map[int64]*Session{}, at: time.Unix(1000, 0)}
	mk := func(id, gid int64, name, role string) guildWho {
		return guildWho{ID: id, Gid: gid, Name: name, Role: role, Mark: json.RawMessage(`{"f":1}`)}
	}
	g.dir = &fakeDir{m: map[int64]guildWho{1: mk(1, 10, "Rồng", "master"), 2: mk(2, 10, "Rồng", "member"), 3: mk(3, 10, "Rồng", "vice"),
		4: mk(4, 20, "Hổ", "master"), 5: mk(5, 20, "Hổ", "member"), 6: mk(6, 30, "Cá", "master")}}
	g.r = NewGvgRelay(h, w, g.dir)
	g.r.now = func() time.Time { return g.at }
	w.SetLink(g.eng)
	for _, id := range []int64{1, 2, 3, 4, 5, 6, 9} {
		s := NewSession(id, "P"+string(rune('0'+id)))
		h.Connect(s)
		drain(s)
		g.s[id] = s
	}
	return g
}

func (g *gvgRig) want(err, code error) {
	g.t.Helper()
	if err != code {
		g.t.Fatalf("muốn %v, được %v", code, err)
	}
}

func (g *gvgRig) bring(master, id int64) { // hội trưởng mời, thành viên đồng ý
	g.t.Helper()
	g.want(g.r.Invite(g.s[master], []int64{id}), nil)
	g.want(g.r.Answer(g.s[id], true, false), nil)
}

// full: phòng 2 hội {1,2,3} – {4,5}
func (g *gvgRig) full() *gvgRoom {
	g.t.Helper()
	g.want(g.r.Create(g.s[1]), nil)
	room := g.r.of[g.s[1]]
	g.want(g.r.Join(g.s[4], room.code), nil)
	g.bring(1, 2)
	g.bring(1, 3)
	g.bring(4, 5)
	return room
}

func (g *gvgRig) out(id int64, reason string) {
	g.t.Helper()
	m := lastOf(drain(g.s[id]), "gvg_out")
	if m == nil || m["reason"] != reason {
		g.t.Fatalf("%d phải bị ra vì %q: %v", id, reason, m)
	}
	if g.r.of[g.s[id]] != nil || g.s[id].gvg != "" {
		g.t.Fatalf("%d còn kẹt trong phòng", id)
	}
}

func TestGvgOnlyMasters(t *testing.T) {
	g := newGvgRig(t)
	g.want(g.r.Create(g.s[2]), errNotMaster)
	g.want(g.r.Create(g.s[3]), errNotMaster) // hội phó cũng không
	g.want(g.r.Create(g.s[9]), errNoGuild)
	g.want(g.r.Create(g.s[1]), nil)
	code := g.r.of[g.s[1]].code
	g.want(g.r.Create(g.s[1]), errGuildInRoom)
	g.want(g.r.Join(g.s[5], code), errNotMaster)
	g.want(g.r.Join(g.s[1], code), errSameGuild)
	g.want(g.r.Join(g.s[4], code), nil)
	g.want(g.r.Join(g.s[6], code), errFull) // đủ 2 hội trưởng: hội thứ ba không vào được
	if _, err := g.r.hub.CreateRoom(g.s[1], "x", "classic", "map_one", 4); err != errInRoom {
		t.Fatalf("đang ở phòng hội không tạo phòng thường: %v", err)
	}
}

func TestGvgInvite(t *testing.T) {
	g := newGvgRig(t)
	g.want(g.r.Create(g.s[1]), nil)
	g.want(g.r.Invite(g.s[1], []int64{2, 3, 5, 9, 77, 2, 1}), nil)
	m := lastOf(drain(g.s[1]), "gvg_invited")
	if len(m["ids"].([]any)) != 2 || m["skipped"] != float64(3) { // 5 hội khác, 9 không hội, 77 ngoại tuyến
		t.Fatalf("lời mời: %v", m)
	}
	if lastOf(drain(g.s[5]), "gvg_invite") != nil {
		t.Fatal("mời được người hội khác")
	}
	if i := lastOf(drain(g.s[2]), "gvg_invite"); i == nil || i["guild"] != "Rồng" {
		t.Fatalf("thành viên không nhận lời mời: %v", i)
	}
	g.want(g.r.Answer(g.s[5], true, false), errNoInvite) // không có lời mời thì không vào được
	g.want(g.r.Answer(g.s[2], true, false), nil)
	g.want(g.r.Answer(g.s[3], false, false), nil)
	if a := lastOf(drain(g.s[1]), "gvg_answered"); a == nil || a["reason"] != "refused" {
		t.Fatalf("hội trưởng phải biết bị từ chối: %v", a)
	}
	g.want(g.r.Invite(g.s[2], []int64{3}), errNotMaster) // thành viên không mời được
	// hết hạn
	g.at = g.at.Add(gvgInviteGap)
	g.want(g.r.Invite(g.s[1], []int64{3}), nil)
	g.at = g.at.Add(gvgInviteTTL)
	g.want(g.r.Answer(g.s[3], true, false), errNoInvite)
	// máy tự báo đang trong trận (chơi tập với máy: server không biết)
	g.want(g.r.Invite(g.s[1], []int64{3}), nil)
	g.want(g.r.Answer(g.s[3], false, true), nil)
	if a := lastOf(drain(g.s[1]), "gvg_answered"); a == nil || a["reason"] != "busy" {
		t.Fatalf("phải báo đang bận: %v", a)
	}
	g.at = g.at.Add(gvgInviteGap)
	// người đã ở phòng: báo đang bận, không gửi lời mời
	drain(g.s[2])
	g.want(g.r.Invite(g.s[1], []int64{2}), nil)
	if m := lastOf(drain(g.s[1]), "gvg_invited"); len(m["busy"].([]any)) != 1 || lastOf(drain(g.s[2]), "gvg_invite") != nil {
		t.Fatalf("người đang bận: %v", m)
	}
	// mời rồi bị đuổi khỏi hội trước khi trả lời
	g.want(g.r.Invite(g.s[1], []int64{3}), nil)
	g.dir.mu.Lock()
	delete(g.dir.m, 3)
	g.dir.mu.Unlock()
	g.want(g.r.Answer(g.s[3], true, false), errNoGuild)
}

func TestGvgSideMax(t *testing.T) {
	g := newGvgRig(t)
	g.want(g.r.Create(g.s[1]), nil)
	for i := int64(100); i < 100+gvgSideMax; i++ {
		g.dir.m[i] = guildWho{ID: i, Gid: 10, Name: "Rồng", Role: "member"}
		g.s[i] = NewSession(i, "M")
		g.r.hub.Connect(g.s[i])
	}
	for i := int64(100); i < 100+gvgSideMax-1; i++ {
		drain(g.s[1])
		g.bring(1, i)
	}
	g.want(g.r.Invite(g.s[1], []int64{100 + gvgSideMax - 1}), errFull) // 20 người kể cả hội trưởng
}

func TestGvgKickAndMasterLeave(t *testing.T) {
	g := newGvgRig(t)
	room := g.full()
	g.want(g.r.Kick(g.s[4], 1), errNotHost)  // khách không đuổi được chủ phòng
	g.want(g.r.Kick(g.s[1], 5), errNotFound) // không đuổi lẻ người bên kia
	g.want(g.r.Kick(g.s[2], 3), errNotMaster)
	g.want(g.r.Kick(g.s[1], 4), nil) // đuổi hội trưởng kia: cả bên kia ra
	g.out(4, "side_kicked")
	g.out(5, "side_kicked")
	g.want(g.r.Join(g.s[6], room.code), nil) // chỗ trống lại: hội khác vào được
	g.r.Leave(g.s[1])                        // chủ phòng mất kết nối: cả hội ra, hội kia thành chủ phòng
	g.out(2, "master_left")
	g.out(3, "master_left")
	if room.host.members[0] != g.s[6] {
		t.Fatal("hội còn lại phải thành chủ phòng")
	}
	g.want(g.r.LeaveRoom(g.s[6]), nil)
	if len(g.r.rooms) != 0 {
		t.Fatal("phòng trống phải bị xoá")
	}
}

func TestGvgMatch(t *testing.T) {
	g := newGvgRig(t)
	var mu sync.Mutex
	got := map[int64]int{}
	done := make(chan bool, 4)
	g.r.points = func(_ string, p map[int64]int) {
		mu.Lock()
		for k, v := range p {
			got[k] = v
		}
		mu.Unlock()
		done <- true
	}
	g.want(g.r.Create(g.s[1]), nil)
	g.want(g.r.Start(g.s[1]), errNoFoe)
	g.want(g.r.LeaveRoom(g.s[1]), nil)
	g.at = g.at.Add(time.Minute)
	room := g.full()
	g.want(g.w.Join(g.s[2], worldJoinMsg{Mode: "guild"}), errNotInWorld) // chưa bắt đầu
	g.want(g.w.Join(g.s[2], worldJoinMsg{Mode: "arena"}), errInRoom)
	g.want(g.w.Join(g.s[9], worldJoinMsg{Mode: "guild"}), errNotInRoom)
	g.want(g.r.Start(g.s[4]), errNotHost)
	delete(g.dir.m, 3) // 3 đã bị đuổi khỏi hội: tới lúc bắt đầu thì bị mời ra
	g.want(g.r.Start(g.s[1]), nil)
	g.out(3, "not_member")
	if m := g.eng.last("gvg_new"); m == nil || len(m["guilds"].([]any)) != 2 || m["mid"] != room.mid {
		t.Fatalf("worldd phải nhận trận mới: %v", m)
	}
	for _, id := range []int64{1, 2, 4, 5} {
		if lastOf(drain(g.s[id]), "gvg_go") == nil {
			t.Fatalf("%d không được gọi vào trận", id)
		}
	}
	for id, side := range map[int64]float64{1: 0, 2: 0, 4: 1} {
		g.want(g.w.Join(g.s[id], worldJoinMsg{Mode: "guild"}), nil)
		if j := g.eng.last("join"); j["side"] != side || j["mid"] != room.mid {
			t.Fatalf("%d vào sai bên: %v", id, j)
		}
	}
	g.want(g.r.Kick(g.s[1], 4), errPlaying)
	g.w.fromEngine([]byte(`{"t":"gvg_over","mid":"` + room.mid + `","win":0,"score":[7,3],"sec":120}`))
	<-done
	mu.Lock()
	if len(got) != 3 || got[1] != guildPtsWin || got[2] != guildPtsWin || got[4] != guildPtsPlay { // 5 không vào trận
		t.Fatalf("điểm hội: %v", got)
	}
	mu.Unlock()
	if o := lastOf(drain(g.s[4]), "gvg_over"); o == nil || o["win"] != float64(0) || room.playing || g.w.in(g.s[1]) {
		t.Fatalf("hết trận phải về phòng chờ: %v", o)
	}
	// trận 2: hội trưởng kia bỏ giữa chừng -> cả bên ra, xử thua
	g.want(g.r.Start(g.s[1]), nil)
	g.r.Leave(g.s[4])
	g.out(5, "master_left")
	if f := g.eng.last("gvg_forfeit"); f == nil || f["side"] != float64(1) || f["mid"] != room.mid {
		t.Fatalf("phải xử thua bên bỏ cuộc: %v", f)
	}
	// mất worldd: về phòng chờ
	g.w.SetLink(nil)
	if room.playing {
		t.Fatal("mất worldd mà phòng còn đang đấu")
	}
}
