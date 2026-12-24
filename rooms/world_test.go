package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func worldMsgs(s *Session) []map[string]any { return drain(s) }

func findType(ms []map[string]any, typ string) map[string]any {
	for _, m := range ms {
		if m["t"] == typ {
			return m
		}
	}
	return nil
}

// Chưa có worldd: vào bản đồ lớn báo no_world (client tự chơi trong máy).
func TestWorldJoinNoEngine(t *testing.T) {
	h := NewHub(1)
	w := NewWorldRelay(h)
	a := NewSession(1, "A")
	h.Connect(a)
	ok, err := w.Dispatch(a, "world_join", []byte(`{"t":"world_join","mode":"arena"}`))
	if !ok || err != errNoWorld {
		t.Fatalf("phải báo no_world, có %v %v", ok, err)
	}
	if ok, _ := w.Dispatch(a, "chat", nil); ok {
		t.Fatal("tin không phải world_* không được nhận")
	}
}

// Vào một mình: chuyển cho worldd đủ tên, ngoại hình, túi đồ đã lọc; chế độ lạ bị từ chối.
func TestWorldJoinSolo(t *testing.T) {
	h := NewHub(1)
	w := NewWorldRelay(h)
	eng := &fakeEngine{}
	w.SetLink(eng)
	a := NewSession(7, "An")
	h.Connect(a)
	h.SetLook(a, map[string]string{"char": "giot"})
	if _, err := w.Dispatch(a, "world_join", []byte(`{"mode":"normal"}`)); err != errBadMode {
		t.Fatalf("chế độ không phải bản đồ lớn: %v", err)
	}
	raw := `{"mode":"arena","map":"2","bar":["needle","bad key!"],"bag":{"needle":3,"shield":5000,"x y":1},"role":"king"}`
	if _, err := w.Dispatch(a, "world_join", []byte(raw)); err != nil {
		t.Fatal(err)
	}
	if len(eng.sent) != 1 {
		t.Fatalf("phải gửi 1 join: %v", eng.sent)
	}
	j := eng.sent[0]
	bag := j["bag"].(map[string]any)
	if j["t"] != "join" || j["uid"].(float64) != 7 || j["name"] != "An" || j["mode"] != "arena" || j["map"].(float64) != 2 ||
		j["party"] != "" || j["role"] != "" || j["look"].(map[string]any)["char"] != "giot" {
		t.Fatalf("join sai: %v", j)
	}
	if len(j["bar"].([]any)) != 1 || bag["needle"].(float64) != 3 || bag["shield"].(float64) != 999 || len(bag) != 2 {
		t.Fatalf("túi đồ phải được lọc: %v %v", j["bar"], bag)
	}
}

// Phòng 2 người: chủ phòng vào -> người kia nhận world_go; cả hai cùng party = mã phòng.
func TestWorldJoinParty(t *testing.T) {
	h := NewHub(1)
	w := NewWorldRelay(h)
	eng := &fakeEngine{}
	w.SetLink(eng)
	a, b := NewSession(1, "A"), NewSession(2, "B")
	h.Connect(a)
	h.Connect(b)
	code, err := h.CreateRoom(a, "r", "world_arena", "beach_1", 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.JoinRoom(b, code); err != nil {
		t.Fatal(err)
	}
	drain(a)
	drain(b)
	if err := w.Join(a, worldJoinMsg{Mode: "arena", Map: "1"}); err != nil {
		t.Fatal(err)
	}
	g := findType(worldMsgs(b), "world_go")
	if g == nil || g["mode"] != "arena" || g["map"].(float64) != 1 {
		t.Fatalf("người trong phòng phải nhận world_go: %v", g)
	}
	if err := w.Join(b, worldJoinMsg{Mode: "arena", Map: "1"}); err != nil {
		t.Fatal(err)
	}
	if len(eng.sent) != 2 || eng.sent[0]["party"] != code || eng.sent[1]["party"] != code {
		t.Fatalf("cả phòng phải chung party %q: %v", code, eng.sent)
	}
	if hasType(worldMsgs(a), "world_go") {
		t.Fatal("người đã ở bản đồ không nhận lại world_go")
	}
}

// Lệnh được lọc; trạng thái chỉ tới đúng người; ngắt kết nối thì rời; phiên cũ không đá phiên mới khỏi bản đồ.
func TestWorldInputStateLeave(t *testing.T) {
	h := NewHub(1)
	w := NewWorldRelay(h)
	eng := &fakeEngine{}
	w.SetLink(eng)
	a, b := NewSession(1, "A"), NewSession(2, "B")
	h.Connect(a)
	h.Connect(b)
	if err := w.Input(a, map[string]any{"dir": "up"}); err != errNotInWorld {
		t.Fatalf("chưa vào bản đồ: %v", err)
	}
	w.Join(a, worldJoinMsg{Mode: "paint"})
	w.Join(b, worldJoinMsg{Mode: "paint"})
	eng.sent = nil
	var inp map[string]any
	json.Unmarshal([]byte(`{"dir":"left","dir2":"diag","bomb":true,"ctrl":false,"skill":2,"bag":9,"view":[10,499],"x":1}`), &inp)
	if err := w.Input(a, inp); err != nil {
		t.Fatal(err)
	}
	got := eng.sent[0]["inp"].(map[string]any)
	if got["dir"] != "left" || got["bomb"] != true || got["skill"].(float64) != 2 || len(got) != 4 {
		t.Fatalf("lệnh phải lọc: %v", got)
	}
	if v := got["view"].([]any); v[0].(float64) != 10 || v[1].(float64) != 499 {
		t.Fatalf("view sai: %v", v)
	}
	drain(a)
	drain(b)
	w.fromEngine([]byte(`{"t":"wstate","uid":2,"s":"QUJD"}`))
	if hasType(worldMsgs(a), "wstate") {
		t.Fatal("trạng thái của B không được tới A")
	}
	if m := findType(worldMsgs(b), "wstate"); m == nil || m["s"] != "QUJD" {
		t.Fatal("B phải nhận trạng thái của mình")
	}
	// B đăng nhập máy khác: phiên cũ rời không được xoá phiên mới
	b2 := NewSession(2, "B")
	b2.Issued = b.Issued.Add(1)
	h.Connect(b2)
	w.Join(b2, worldJoinMsg{Mode: "paint"})
	eng.sent = nil
	w.Leave(b)
	if len(eng.sent) != 0 {
		t.Fatalf("phiên cũ rời không được gửi leave: %v", eng.sent)
	}
	w.Leave(b2)
	if len(eng.sent) != 1 || eng.sent[0]["t"] != "leave" || eng.sent[0]["uid"].(float64) != 2 {
		t.Fatalf("phải gửi leave: %v", eng.sent)
	}
	// worldd từ chối -> lỗi world_join tới người chơi
	w.fromEngine([]byte(`{"t":"wfail","uid":1,"code":"full"}`))
	if m := findType(worldMsgs(a), "error"); m == nil || m["op"] != "world_join" || m["code"] != "full" {
		t.Fatalf("phải báo lỗi vào bản đồ: %v", m)
	}
	// mất worldd: ai còn ở bản đồ nhận world_end
	w.Join(a, worldJoinMsg{Mode: "paint"})
	drain(a)
	w.SetLink(nil)
	if m := findType(worldMsgs(a), "world_end"); m == nil || m["reason"] != "engine_lost" {
		t.Fatal("mất worldd phải báo world_end")
	}
	if err := w.Input(a, map[string]any{}); err != errNotInWorld {
		t.Fatal("sau khi mất worldd không còn ở bản đồ")
	}
}

// Qua WebSocket thật: worldd nối /worldd bằng khóa, người chơi vào bản đồ qua /ws, trạng thái về đúng người.
func TestWorldEndToEnd(t *testing.T) {
	a := newTestAuth(t)
	hub := NewHub(1)
	srv := &server{hub: hub, v: a.v, names: fakeNames{}, origins: map[string]bool{}, matchdSecret: "s3cret", world: NewWorldRelay(hub)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws", srv.serveWS)
	mux.HandleFunc("GET /worldd", srv.serveWorldd)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	c := dialWS(t, ts.URL)
	c.sendJSON(t, map[string]any{"t": "auth", "token": a.token(t, 5, "access", "bom-game", time.Minute)})
	c.until(t, "welcome")
	c.sendJSON(t, map[string]any{"t": "world_join", "mode": "arena"})
	if e := c.until(t, "error"); e["op"] != "world_join" || e["code"] != "no_world" {
		t.Fatalf("chưa có worldd phải báo no_world: %v", e)
	}

	bad := dialWSPath(t, ts.URL, "/worldd")
	bad.sendJSON(t, map[string]any{"t": "hello", "secret": "sai"})
	if e := bad.until(t, "error"); e["code"] != "unauthorized" {
		t.Fatalf("sai khóa phải bị từ chối: %v", e)
	}
	wd := dialWSPath(t, ts.URL, "/worldd")
	wd.sendJSON(t, map[string]any{"t": "hello", "secret": "s3cret"})
	wd.until(t, "welcome")

	c.sendJSON(t, map[string]any{"t": "world_join", "mode": "arena", "bag": map[string]any{"needle": 2}})
	j := wd.until(t, "join")
	if j["uid"].(float64) != 5 || j["mode"] != "arena" || j["name"] != "P5" {
		t.Fatalf("worldd phải nhận join: %v", j)
	}
	c.sendJSON(t, map[string]any{"t": "world_input", "inp": map[string]any{"dir": "down", "bomb": true}})
	if in := wd.until(t, "input"); in["inp"].(map[string]any)["dir"] != "down" {
		t.Fatalf("worldd phải nhận lệnh: %v", in)
	}
	wd.sendJSON(t, map[string]any{"t": "wstate", "uid": 5, "s": "SGVsbG8="})
	if st := c.until(t, "wstate"); st["s"] != "SGVsbG8=" {
		t.Fatalf("người chơi phải nhận trạng thái: %v", st)
	}
	c.sendJSON(t, map[string]any{"t": "world_leave"})
	if l := wd.until(t, "leave"); l["uid"].(float64) != 5 {
		t.Fatalf("worldd phải nhận leave: %v", l)
	}
	// worldd ngắt khi đang chơi: người chơi nhận world_end
	c.sendJSON(t, map[string]any{"t": "world_join", "mode": "boss"})
	wd.until(t, "join")
	wd.c.Close()
	if e := c.until(t, "world_end"); e["reason"] != "engine_lost" {
		t.Fatalf("mất worldd phải báo world_end: %v", e)
	}
}

func dialWSPath(t *testing.T, base, path string) *testClient {
	t.Helper()
	u, _ := url.Parse(base)
	c, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", path, u.Host, key)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake %s: %v %v", path, err, resp)
	}
	return &testClient{c: c, br: br}
}

// Túi mang vào không nhiều hơn túi thật ở server; không đọc được hồ sơ thì tay không.
func TestWorldJoinRealBag(t *testing.T) {
	h := NewHub(1)
	w := NewWorldRelay(h)
	eng := &fakeEngine{}
	w.SetLink(eng)
	a := NewSession(7, "An")
	h.Connect(a)
	var fail error
	w.stock = func(id int64) (map[string]float64, error) {
		if id != 7 {
			t.Fatalf("hỏi nhầm người: %d", id)
		}
		if fail != nil {
			return nil, fail
		}
		return map[string]float64{"needle": 2, "shield": 0, "dart": 5}, nil
	}
	raw := []byte(`{"mode":"arena","bag":{"needle":999,"shield":999,"potion":999,"dart":1}}`)
	if _, err := w.Dispatch(a, "world_join", raw); err != nil {
		t.Fatal(err)
	}
	bag := eng.sent[len(eng.sent)-1]["bag"].(map[string]any)
	if len(bag) != 2 || bag["needle"].(float64) != 2 || bag["dart"].(float64) != 1 {
		t.Fatalf("túi khai khống: %v", bag)
	}
	fail = errNoWorld
	if _, err := w.Dispatch(a, "world_join", raw); err != nil {
		t.Fatal(err)
	}
	if bag := eng.sent[len(eng.sent)-1]["bag"].(map[string]any); len(bag) != 0 {
		t.Fatalf("không đọc được hồ sơ mà vẫn có đồ: %v", bag)
	}
}

// Việc nặng: liền tay 8 lần, sau đó 1 lần/giây.
func TestHeavyOK(t *testing.T) {
	h := NewHub(1)
	a := NewSession(1, "A")
	now := time.Now()
	n := 0
	for i := 0; i < 40; i++ {
		if h.heavyOK(a, now) {
			n++
		}
	}
	if n != heavyBurst {
		t.Fatalf("liền tay được %d", n)
	}
	if !h.heavyOK(a, now.Add(1100*time.Millisecond)) || h.heavyOK(a, now.Add(1200*time.Millisecond)) {
		t.Fatal("phải hồi 1 lượt mỗi giây")
	}
}

// Kéo cần chéo / bấm dồn dập quá mức tin: bỏ bớt, KHÔNG ngắt (trước đây ngắt -> văng khỏi ván, bóng đứng yên không nổ).
// Lệnh thả phím vẫn phải tới worldd.
func TestWorldInputBurstKeepsConnection(t *testing.T) {
	a := newTestAuth(t)
	hub := NewHub(1)
	srv := &server{hub: hub, v: a.v, names: fakeNames{}, origins: map[string]bool{}, matchdSecret: "s3cret", world: NewWorldRelay(hub)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws", srv.serveWS)
	mux.HandleFunc("GET /worldd", srv.serveWorldd)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	wd := dialWSPath(t, ts.URL, "/worldd")
	wd.sendJSON(t, map[string]any{"t": "hello", "secret": "s3cret"})
	wd.until(t, "welcome")
	c := dialWS(t, ts.URL)
	c.sendJSON(t, map[string]any{"t": "auth", "token": a.token(t, 5, "access", "bom-game", time.Minute)})
	c.until(t, "welcome")
	c.sendJSON(t, map[string]any{"t": "world_join", "mode": "boss"})
	wd.until(t, "join")
	for i := 0; i < 90; i++ {
		c.sendJSON(t, map[string]any{"t": "world_input", "inp": map[string]any{"dir": []string{"up", "left"}[i%2]}})
	}
	c.sendJSON(t, map[string]any{"t": "world_input", "inp": map[string]any{"dir": ""}})
	n := 0
	for {
		in := wd.until(t, "input")
		n++
		if in["inp"].(map[string]any)["dir"] == "" {
			break
		}
	}
	if n > maxMsgPerSec+1 {
		t.Fatalf("worldd nhận %d lệnh, phải bị bỏ bớt", n)
	}
	time.Sleep(1100 * time.Millisecond)
	c.sendJSON(t, map[string]any{"t": "ping"})
	c.until(t, "pong")
}
