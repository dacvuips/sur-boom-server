package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Hội (guild.go) với Postgres thật — cần TEST_DATABASE_URL trỏ vào database RIÊNG (bom_test), như economy_test.go.

func guildMux(s *server) *http.ServeMux {
	mux := http.NewServeMux()
	s.routeGuild(mux)
	return mux
}

// guildCall gọi /v1/guild/<cmd> như client: GET với info/list/view, còn lại POST. Trả mã HTTP + JSON.
func guildCall(t *testing.T, s *server, id int64, cmd string, body map[string]any) (int, map[string]any) {
	t.Helper()
	var r *http.Request
	if cmd == "info" || strings.HasPrefix(cmd, "list") || strings.HasPrefix(cmd, "view") {
		r = httptest.NewRequest("GET", "/v1/guild/"+cmd, nil)
	} else {
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		r = httptest.NewRequest("POST", "/v1/guild/"+cmd, bytes.NewReader(b))
	}
	r.Header.Set("Authorization", "Bearer "+accessTok(t, s, id))
	w := httptest.NewRecorder()
	guildMux(s).ServeHTTP(w, r)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// mustGuild: lệnh phải chạy được, trả data.me (hoặc cả thân với GET).
func mustGuild(t *testing.T, s *server, id int64, cmd string, body map[string]any) map[string]any {
	t.Helper()
	code, out := guildCall(t, s, id, cmd, body)
	if code != http.StatusOK {
		t.Fatalf("%s (id %d): %d %v", cmd, id, code, out)
	}
	if me, ok := out["me"].(map[string]any); ok {
		return me
	}
	return out
}

// wantCode: lệnh phải lỗi đúng mã.
func wantCode(t *testing.T, s *server, id int64, cmd string, body map[string]any, code string) {
	t.Helper()
	st, out := guildCall(t, s, id, cmd, body)
	if st == http.StatusOK || out["code"] != code {
		t.Fatalf("%s (id %d): muốn lỗi %s, được %d %v", cmd, id, code, st, out)
	}
}

func guildOf(me map[string]any) map[string]any {
	g, _ := me["guild"].(map[string]any)
	return g
}

func members(me map[string]any) []any {
	g := guildOf(me)
	if g == nil {
		return nil
	}
	arr, _ := g["members"].([]any)
	return arr
}

func memberRole(me map[string]any, id int64) string {
	for _, m := range members(me) {
		mm := m.(map[string]any)
		if int64(mm["id"].(float64)) == id {
			return mm["role"].(string)
		}
	}
	return ""
}

func gidOf(me map[string]any) float64 { return guildOf(me)["gid"].(float64) }

func setStock(t *testing.T, s *server, id int64, key string, n int64) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	p, err := lockProfile(ctx, tx, id)
	if err != nil {
		t.Fatal(err)
	}
	p.stockMap()[key] = n
	if err := p.save(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestGuildCheckName(t *testing.T) {
	ok := []string{"Bóng Xanh", "Thủy Tặc", "Rồng Nước 2", "ab"}
	for _, n := range ok {
		if err := checkGuildName(n); err != nil {
			t.Errorf("%q phải hợp lệ: %v", n, err)
		}
	}
	bad := map[string]*apiError{"a": errGuildName, " ab": errGuildName, "ab ": errGuildName, "a  b": errGuildName,
		"quá dài quá dài quá": errGuildName, "ab!": errGuildName, "Fuck team": errNameBad, "GM": errNameRes,
		"admin pro": errNameRes, "Hệ Thống": errNameRes}
	for n, want := range bad {
		if err := checkGuildName(n); !isCode(err, want) {
			t.Errorf("%q: muốn %s, được %v", n, want.Code, err)
		}
	}
}

func TestGuildCreateJoinFlow(t *testing.T) {
	s := testDB(t)
	boss := newAcc(t, s, map[string]any{"coins": guildCreateFee + 100})
	poor := newAcc(t, s, map[string]any{"coins": 10})
	b := newAcc(t, s, map[string]any{})
	c := newAcc(t, s, map[string]any{})

	if me := mustGuild(t, s, boss.ID, "info", nil); me["guild"] != nil || me["coins"].(float64) != guildCreateFee+100 {
		t.Fatalf("chưa có hội: %v", me)
	}
	wantCode(t, s, poor.ID, "create", map[string]any{"name": "Hội Nghèo"}, "not_enough_coins")
	wantCode(t, s, boss.ID, "create", map[string]any{"name": "x"}, "bad_guild_name")
	me := mustGuild(t, s, boss.ID, "create", map[string]any{"name": "Thủy Tặc", "mark": map[string]any{"f": 30, "fc": -1, "s": 5, "sc": 3},
		"intro": "  Hội thử  ", "open": false})
	g := guildOf(me)
	if g == nil || me["role"] != roleMaster || g["name"] != "Thủy Tặc" || g["open"] != false || g["intro"] != "Hội thử" {
		t.Fatalf("tạo hội: %v", me)
	}
	if mk := g["mark"].(map[string]any); mk["f"].(float64) != 6 || mk["fc"].(float64) != 17 {
		t.Fatalf("biểu tượng phải về đúng khoảng: %v", mk)
	}
	if me["coins"].(float64) != 100 || ledgerCount(t, s, boss.ID, "guild_create") != 1 {
		t.Fatalf("phí tạo hội: coins %v, nhật ký %d", me["coins"], ledgerCount(t, s, boss.ID, "guild_create"))
	}
	gid := gidOf(me)
	wantCode(t, s, boss.ID, "create", map[string]any{"name": "Hội Khác"}, "in_guild")
	rich := newAcc(t, s, map[string]any{"coins": guildCreateFee})
	wantCode(t, s, rich.ID, "create", map[string]any{"name": "THỦY TẶC"}, "guild_name_taken")

	// tìm hội / xem hội
	if out := mustGuild(t, s, b.ID, "list?q="+url.QueryEscape("THỦY"), nil); len(out["guilds"].([]any)) != 1 {
		t.Fatalf("tìm hội: %v", out)
	}
	view := mustGuild(t, s, b.ID, fmt.Sprintf("view?gid=%d", int64(gid)), nil)["guild"].(map[string]any)
	if view["master"] != boss.Username || view["members"].(float64) != 1 || len(view["top"].([]any)) != 1 {
		t.Fatalf("xem hội: %v", view)
	}
	wantCode(t, s, b.ID, "view?gid=999", nil, "not_found")

	// hội Duyệt: gửi đơn, huỷ, gửi lại, hội trưởng nhận
	if code, out := guildCall(t, s, b.ID, "apply", map[string]any{"gid": gid}); code != 200 || out["joined"] != false {
		t.Fatalf("gửi đơn: %d %v", code, out)
	}
	if me := mustGuild(t, s, b.ID, "info", nil); me["pending"] == nil {
		t.Fatalf("phải thấy đơn đang chờ: %v", me)
	}
	wantCode(t, s, b.ID, "apply", map[string]any{"gid": gid}, "applied")
	wantCode(t, s, b.ID, "create", map[string]any{"name": "Hội Của B"}, "applied")
	mustGuild(t, s, b.ID, "cancel", nil)
	mustGuild(t, s, b.ID, "join", map[string]any{"gid": gid}) // hội Duyệt: "join" cũng thành gửi đơn
	mustGuild(t, s, c.ID, "apply", map[string]any{"gid": gid})
	if reqs := guildOf(mustGuild(t, s, boss.ID, "info", nil))["requests"].([]any); len(reqs) != 2 {
		t.Fatalf("hội trưởng phải thấy 2 đơn: %v", reqs)
	}
	wantCode(t, s, c.ID, "approve", map[string]any{"id": b.ID}, "no_guild")
	mustGuild(t, s, boss.ID, "approve", map[string]any{"id": b.ID})
	mustGuild(t, s, boss.ID, "reject", map[string]any{"id": c.ID})
	wantCode(t, s, boss.ID, "approve", map[string]any{"id": c.ID}, "no_request")
	meB := mustGuild(t, s, b.ID, "info", nil)
	if meB["role"] != roleMember || len(guildOf(meB)["requests"].([]any)) != 0 {
		t.Fatalf("thành viên thường: vào hội, không thấy đơn: %v", meB)
	}
	if me := mustGuild(t, s, c.ID, "info", nil); me["guild"] != nil || me["pending"] != nil {
		t.Fatalf("bị từ chối: không còn đơn: %v", me)
	}

	// quyền: thành viên không duyệt / đăng thông báo được; phong phó rồi phó đăng được
	wantCode(t, s, b.ID, "notice", map[string]any{"text": "x"}, "no_permission")
	mustGuild(t, s, boss.ID, "promote", map[string]any{"id": b.ID})
	mustGuild(t, s, b.ID, "notice", map[string]any{"text": "Tối nay 9h đánh hội"})
	wantCode(t, s, b.ID, "notice", map[string]any{"text": strings.Repeat("a", guildNoticeMax+1)}, "too_long")
	wantCode(t, s, b.ID, "settings", map[string]any{"open": true}, "no_permission")
	wantCode(t, s, b.ID, "kick", map[string]any{"id": boss.ID}, "no_permission")
	wantCode(t, s, boss.ID, "kick", map[string]any{"id": c.ID}, "not_member")
	wantCode(t, s, boss.ID, "leave", nil, "master_leave")

	// hội Tự do: c vào ngay
	me = mustGuild(t, s, boss.ID, "settings", map[string]any{"open": true, "intro": "Ai cũng vào được"})
	if g := guildOf(me); g["open"] != true || g["notice"] != "Tối nay 9h đánh hội" {
		t.Fatalf("đổi cài đặt: %v", g)
	}
	if code, out := guildCall(t, s, c.ID, "join", map[string]any{"gid": gid}); code != 200 || out["joined"] != true {
		t.Fatalf("vào hội Tự do: %d %v", code, out)
	}

	// nhường hội trưởng, rời hội, đuổi
	me = mustGuild(t, s, boss.ID, "transfer", map[string]any{"id": b.ID})
	if memberRole(me, b.ID) != roleMaster || memberRole(me, boss.ID) != roleVice {
		t.Fatalf("nhường chức: %v", members(me))
	}
	wantCode(t, s, boss.ID, "kick", map[string]any{"id": b.ID}, "no_permission")
	mustGuild(t, s, boss.ID, "kick", map[string]any{"id": c.ID}) // phó đuổi được thành viên thường
	if me := mustGuild(t, s, c.ID, "info", nil); me["guild"] != nil {
		t.Fatalf("bị đuổi: không còn hội: %v", me)
	}
	if me := mustGuild(t, s, boss.ID, "leave", nil); me["guild"] != nil {
		t.Fatalf("rời hội: %v", me)
	}

	// giải tán: tên cũ bị giữ tạm
	mustGuild(t, s, b.ID, "disband", nil)
	if me := mustGuild(t, s, b.ID, "info", nil); me["guild"] != nil {
		t.Fatalf("giải tán: %v", me)
	}
	wantCode(t, s, rich.ID, "create", map[string]any{"name": "thủy tặc"}, "guild_name_old")
}

func TestGuildCapacityAndCards(t *testing.T) {
	s := testDB(t)
	boss := newAcc(t, s, map[string]any{"coins": guildCreateFee})
	gid := gidOf(mustGuild(t, s, boss.ID, "create", map[string]any{"name": "Nhỏ Xíu"}))
	ctx := context.Background()
	// đầy hội: thêm thẳng thành viên tới sức chứa mức 1
	for i := 1; i < int(guildCaps[0]); i++ {
		a := newAcc(t, s, map[string]any{})
		if _, err := s.db.Exec(ctx, `INSERT INTO guild_members(account_id, gid, role) VALUES ($1, $2, 'member')`, a.ID, gid); err != nil {
			t.Fatal(err)
		}
	}
	late := newAcc(t, s, map[string]any{})
	wantCode(t, s, late.ID, "join", map[string]any{"gid": gid}, "guild_full")

	wantCode(t, s, boss.ID, "upgrade", nil, "need_guild_card")
	setStock(t, s, boss.ID, cardGuildCap, 1)
	me := mustGuild(t, s, boss.ID, "upgrade", nil)
	if guildOf(me)["tier"].(float64) != 2 || me["cards"].(map[string]any)["cap"].(float64) != 0 {
		t.Fatalf("nâng cấp hội: %v", me)
	}
	mustGuild(t, s, late.ID, "join", map[string]any{"gid": gid})
	if _, err := s.db.Exec(ctx, `UPDATE guilds SET tier = $2 WHERE gid = $1`, gid, len(guildCaps)); err != nil {
		t.Fatal(err)
	}
	setStock(t, s, boss.ID, cardGuildCap, 1)
	wantCode(t, s, boss.ID, "upgrade", nil, "guild_max_tier")

	// đổi tên: cần thẻ, hội đủ 30 ngày, 2 lần cách nhau 30 ngày
	wantCode(t, s, late.ID, "rename", map[string]any{"name": "Tên Mới"}, "guild_rename_master")
	wantCode(t, s, boss.ID, "rename", map[string]any{"name": "Tên Mới"}, "guild_rename_no_card")
	setStock(t, s, boss.ID, cardGuildName, 2)
	wantCode(t, s, boss.ID, "rename", map[string]any{"name": "Nhỏ Xíu"}, "guild_name_same")
	wantCode(t, s, boss.ID, "rename", map[string]any{"name": "Tên Mới"}, "guild_rename_too_new")
	s.db.Exec(ctx, `UPDATE guilds SET created_at = now() - interval '40 days' WHERE gid = $1`, gid)
	me = mustGuild(t, s, boss.ID, "rename", map[string]any{"name": "Tên Mới"})
	if guildOf(me)["name"] != "Tên Mới" || me["cards"].(map[string]any)["name"].(float64) != 1 || ledgerCount(t, s, boss.ID, "guild_rename") != 1 {
		t.Fatalf("đổi tên: %v", me)
	}
	wantCode(t, s, boss.ID, "rename", map[string]any{"name": "Tên Khác"}, "guild_rename_cooldown")
	other := newAcc(t, s, map[string]any{"coins": guildCreateFee})
	wantCode(t, s, other.ID, "create", map[string]any{"name": "Nhỏ Xíu"}, "guild_name_old")

	// game gửi hồ sơ lên không tự thêm thẻ hội được (guard.go: serverStock)
	old := map[string]any{"stock": map[string]any{cardGuildName: int64(1)}}
	sent := map[string]any{"stock": map[string]any{cardGuildName: 5, cardGuildCap: 3}}
	out := map[string]any{}
	guardItems(old, sent, out, newGuardBank(time.Now()))
	if st := out["stock"].(map[string]any); st[cardGuildName] != int64(1) || st[cardGuildCap] != int64(0) {
		t.Fatalf("thẻ hội phải giữ số của server: %v", st)
	}
	out = map[string]any{}
	guardItems(old, map[string]any{"stock": map[string]any{}}, out, newGuardBank(time.Now()))
	if st := out["stock"].(map[string]any); st[cardGuildName] != int64(1) {
		t.Fatalf("máy gửi thiếu mã thẻ hội: vẫn giữ: %v", st)
	}
}

func TestGuildChatAndPoints(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	boss := newAcc(t, s, map[string]any{"coins": guildCreateFee})
	mate := newAcc(t, s, map[string]any{})
	loner := newAcc(t, s, map[string]any{})
	gid := gidOf(mustGuild(t, s, boss.ID, "create", map[string]any{"name": "Gió Lốc"}))
	mustGuild(t, s, mate.ID, "join", map[string]any{"gid": gid})

	who, err := s.guildWhoIs(ctx, []int64{boss.ID, mate.ID, loner.ID}) // server phòng tra hội (Đấu Bang Hội)
	if err != nil || len(who) != 2 {
		t.Fatalf("chỉ 2 người có hội: %v %v", err, who)
	}
	for _, w := range who {
		want := roleMaster
		if w["id"] == mate.ID {
			want = "member"
		}
		if fmt.Sprint(w["gid"]) != fmt.Sprint(gid) || w["name"] != "Gió Lốc" || w["role"] != want {
			t.Fatalf("tra hội sai: %v", w)
		}
	}
	if _, _, err := s.guildChat(ctx, loner.ID, "chào"); !isCode(err, errGuildNone) {
		t.Fatalf("ngoài hội không chat hội được: %v", err)
	}
	if _, _, err := s.guildChat(ctx, boss.ID, "   "); !isCode(err, errEmpty) {
		t.Fatalf("tin rỗng: %v", err)
	}
	if _, _, err := s.guildChat(ctx, boss.ID, strings.Repeat("a", guildChatMax+1)); !isCode(err, errTooLong) {
		t.Fatalf("tin dài: %v", err)
	}
	msg, to, err := s.guildChat(ctx, boss.ID, "Chào cả hội!")
	if err != nil || len(to) != 2 || msg["t"] != "gchat" || msg["text"] != "Chào cả hội!" || msg["name"] != boss.Username {
		t.Fatalf("chat hội: %v %v %v", err, to, msg)
	}
	for i := 0; i < guildChatKeep+20; i++ {
		if _, _, err := s.guildChat(ctx, mate.ID, "tin"); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	s.db.QueryRow(ctx, `SELECT count(*) FROM guild_chat WHERE gid = $1`, gid).Scan(&n)
	if n != guildChatKeep {
		t.Fatalf("chỉ giữ %d dòng cuối, đang có %d", guildChatKeep, n)
	}
	if chat := guildOf(mustGuild(t, s, boss.ID, "info", nil))["chat"].([]any); len(chat) != guildChatShow {
		t.Fatalf("info gửi kèm %d dòng chat, được %d", guildChatShow, len(chat))
	}

	// điểm hội sau trận: +1 mỗi người, thắng +3; cùng mã trận chỉ cộng một lần; người ngoài hội bỏ qua
	pts := []guildPts{{boss.ID, 3}, {mate.ID, 1}, {loner.ID, 1}}
	for i := 0; i < 2; i++ {
		if err := s.guildPoints(ctx, "ABCD-1@x", pts); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.guildPoints(ctx, "ABCD-2@x", []guildPts{{boss.ID, 99}}); err != nil { // quá guildPtsMax: cắt
		t.Fatal(err)
	}
	me := mustGuild(t, s, boss.ID, "info", nil)
	if guildOf(me)["points"].(float64) != 7 {
		t.Fatalf("điểm hội: %v", guildOf(me)["points"])
	}
	for _, m := range members(me) {
		mm := m.(map[string]any)
		want := map[float64]float64{float64(boss.ID): 6, float64(mate.ID): 1}[mm["id"].(float64)]
		if mm["contrib"].(float64) != want {
			t.Fatalf("đóng góp %v", mm)
		}
	}
}

// Tin realtime (pg_notify) tới đúng người: hội trưởng có đơn mới, người xin được nhận.
func TestGuildNotify(t *testing.T) {
	s := testDB(t)
	ctx := context.Background()
	boss := newAcc(t, s, map[string]any{"coins": guildCreateFee})
	b := newAcc(t, s, map[string]any{})
	gid := gidOf(mustGuild(t, s, boss.ID, "create", map[string]any{"name": "Mèo Ú", "open": false}))

	conn, err := s.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+notifyChannel); err != nil {
		t.Fatal(err)
	}
	next := func(c *pgxpool.Conn) map[string]any {
		t.Helper()
		wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		for {
			n, err := c.Conn().WaitForNotification(wctx)
			if err != nil {
				t.Fatalf("chờ tin: %v", err)
			}
			var p map[string]any
			json.Unmarshal([]byte(n.Payload), &p)
			if msg, _ := p["msg"].(map[string]any); msg["t"] == "guild" {
				return p
			}
		}
	}
	mustGuild(t, s, b.ID, "apply", map[string]any{"gid": gid})
	p := next(conn)
	if msg := p["msg"].(map[string]any); msg["ev"] != "req" || msg["name"] != b.Username ||
		p["to"].(float64) != -1 || len(p["tos"].([]any)) != 1 || p["tos"].([]any)[0].(float64) != float64(boss.ID) {
		t.Fatalf("đơn mới phải báo hội trưởng: %v", p)
	}
	mustGuild(t, s, boss.ID, "approve", map[string]any{"id": b.ID})
	p = next(conn)
	if msg := p["msg"].(map[string]any); msg["ev"] != "accepted" || msg["gname"] != "Mèo Ú" || p["to"].(float64) != float64(b.ID) {
		t.Fatalf("được nhận phải báo người xin: %v", p)
	}
}

// GM lập hội không mất 💧 và không ghi nhật ký trừ tiền (guild.go: guildCreateAct).
func TestGuildCreateFreeForGM(t *testing.T) {
	s := testDB(t)
	gm := newAcc(t, s, map[string]any{"coins": 10})
	s.cfg.GMAccounts = []string{gm.Username}
	defer func() { s.cfg.GMAccounts = nil }()

	me := mustGuild(t, s, gm.ID, "create", map[string]any{"name": "Hội GM"})
	if g := guildOf(me); g == nil || me["role"] != roleMaster {
		t.Fatalf("GM phải lập được hội: %v", me)
	}
	if me["coins"].(float64) != 10 {
		t.Fatalf("GM không được trừ 💧: %v", me["coins"])
	}
	if n := ledgerCount(t, s, gm.ID, "guild_create"); n != 0 {
		t.Fatalf("GM miễn phí thì không ghi nhật ký trừ tiền: %d", n)
	}
}
