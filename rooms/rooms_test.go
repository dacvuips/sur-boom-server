package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// ---------------------------------------------------------------- khóa & token thử

type testAuth struct {
	priv ed25519.PrivateKey
	v    verifier
}

func newTestAuth(t *testing.T) testAuth {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return testAuth{priv: priv, v: verifier{keys: map[string]ed25519.PublicKey{"k1": pub}, issuer: "bom-account", audience: "bom-game"}}
}

func (a testAuth) token(t *testing.T, id int64, typ, aud string, ttl time.Duration) string {
	t.Helper()
	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"iss": "bom-account", "aud": aud, "sub": strconv.FormatInt(id, 10), "typ": typ,
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(ttl).Unix(),
	})
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(a.priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ---------------------------------------------------------------- client WebSocket thử (không dùng thư viện)

type testClient struct {
	c  net.Conn
	br *bufio.Reader
}

func dialWS(t *testing.T, base string) *testClient {
	t.Helper()
	u, _ := url.Parse(base)
	c, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", u.Host, key)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake: %s", resp.Status)
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != base64.StdEncoding.EncodeToString(sum[:]) {
		t.Fatalf("Sec-WebSocket-Accept sai: %q", got)
	}
	return &testClient{c: c, br: br}
}

func (tc *testClient) sendMasked(t *testing.T, op byte, payload []byte) {
	t.Helper()
	mask := []byte{0x37, 0xfa, 0x21, 0x3d}
	var hdr []byte
	hdr = append(hdr, 0x80|op)
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 0x80|126)
		hdr = binary.BigEndian.AppendUint16(hdr, uint16(n))
	default:
		hdr = append(hdr, 0x80|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	hdr = append(hdr, mask...)
	body := make([]byte, n)
	for i := range payload {
		body[i] = payload[i] ^ mask[i%4]
	}
	if _, err := tc.c.Write(append(hdr, body...)); err != nil {
		t.Fatal(err)
	}
}

func (tc *testClient) sendJSON(t *testing.T, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	tc.sendMasked(t, opText, b)
}

// recv đọc một khung từ server (không che).
func (tc *testClient) recv(timeout time.Duration) (byte, []byte, error) {
	tc.c.SetReadDeadline(time.Now().Add(timeout))
	var h [2]byte
	if _, err := io.ReadFull(tc.br, h[:]); err != nil {
		return 0, nil, err
	}
	op := h[0] & 0x0F
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		io.ReadFull(tc.br, b[:])
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		io.ReadFull(tc.br, b[:])
		n = binary.BigEndian.Uint64(b[:])
	}
	p := make([]byte, n)
	_, err := io.ReadFull(tc.br, p)
	return op, p, err
}

// next trả tin JSON tiếp theo (bỏ qua khung ping).
func (tc *testClient) next(t *testing.T) map[string]any {
	t.Helper()
	for {
		op, p, err := tc.recv(3 * time.Second)
		if err != nil {
			t.Fatalf("đọc tin: %v", err)
		}
		if op == opPing {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(p, &m); err != nil {
			t.Fatalf("JSON sai: %s", p)
		}
		return m
	}
}

// until đọc tin tới khi gặp loại t (bỏ qua tin khác).
func (tc *testClient) until(t *testing.T, typ string) map[string]any {
	t.Helper()
	for i := 0; i < 200; i++ {
		m := tc.next(t)
		if m["t"] == typ {
			return m
		}
	}
	t.Fatalf("không thấy tin %q", typ)
	return nil
}

func startServer(t *testing.T, a testAuth) (*httptest.Server, *Hub) {
	t.Helper()
	hub := NewHub(1)
	s := &server{hub: hub, v: a.v, names: fakeNames{}, origins: map[string]bool{"https://boom.jx1lite.site": true}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws", s.serveWS)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		tk := time.NewTicker(20 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				hub.Tick(0.02)
			}
		}
	}()
	return ts, hub
}

type fakeNames struct{}

func (fakeNames) Nickname(_ context.Context, id int64) (string, error) {
	return fmt.Sprintf("P%d", id), nil
}

// ---------------------------------------------------------------- WebSocket

func TestHeaderTokenList(t *testing.T) {
	h := http.Header{}
	h.Set("Connection", "keep-alive, Upgrade")
	if !headerHasToken(h, "Connection", "upgrade") {
		t.Fatal("Connection: keep-alive, Upgrade phải được nhận")
	}
}

func TestAuthRequiredAndVerified(t *testing.T) {
	a := newTestAuth(t)
	ts, _ := startServer(t, a)
	base := "ws" + strings.TrimPrefix(ts.URL, "http")

	// Tin đầu không phải auth -> need_auth
	c := dialWS(t, base)
	c.sendJSON(t, map[string]any{"t": "move", "x": 0.1})
	if m := c.until(t, "error"); m["code"] != "need_auth" {
		t.Fatalf("muốn need_auth, được %v", m)
	}

	// Token sai loại (pack) -> unauthorized
	c = dialWS(t, base)
	c.sendJSON(t, map[string]any{"t": "auth", "token": a.token(t, 7, "pack", "bom-pack", time.Minute)})
	if m := c.until(t, "error"); m["code"] != "unauthorized" {
		t.Fatalf("muốn unauthorized, được %v", m)
	}

	// Token hợp lệ -> welcome
	c = dialWS(t, base)
	c.sendJSON(t, map[string]any{"t": "auth", "token": a.token(t, 7, "access", "bom-game", time.Minute)})
	if m := c.until(t, "welcome"); m["id"].(float64) != 7 || m["name"] != "P7" {
		t.Fatalf("welcome sai: %v", m)
	}
}

func TestFrameRulesRejected(t *testing.T) {
	a := newTestAuth(t)
	ts, _ := startServer(t, a)
	base := "ws" + strings.TrimPrefix(ts.URL, "http")

	// Khung quá lớn -> server đóng kết nối
	c := dialWS(t, base)
	c.sendMasked(t, opText, []byte(`{"t":"auth","token":"`+strings.Repeat("a", maxMessage+10)+`"}`))
	if op, _, err := c.recv(3 * time.Second); err == nil && op != opClose {
		t.Fatal("khung quá lớn phải bị đóng")
	}

	// Khung không che -> đóng
	c = dialWS(t, base)
	c.c.Write([]byte{0x81, 0x02, 'h', 'i'})
	if op, _, err := c.recv(3 * time.Second); err == nil && op != opClose {
		t.Fatal("khung không che phải bị đóng")
	}
}

func TestPingPongAndOriginCheck(t *testing.T) {
	a := newTestAuth(t)
	ts, _ := startServer(t, a)
	base := "ws" + strings.TrimPrefix(ts.URL, "http")
	c := dialWS(t, base)
	c.sendMasked(t, opPing, []byte("x"))
	op, p, err := c.recv(3 * time.Second)
	if err != nil || op != opPong || string(p) != "x" {
		t.Fatalf("pong sai: op=%d p=%q err=%v", op, p, err)
	}

	// Origin lạ -> 403
	req, _ := http.NewRequest("GET", ts.URL+"/ws", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("origin lạ phải 403, được %s", resp.Status)
	}
}

// ---------------------------------------------------------------- token

func TestVerifierRejectsBadTokens(t *testing.T) {
	a := newTestAuth(t)
	if id, err := a.v.accountID(a.token(t, 5, "access", "bom-game", time.Minute)); err != nil || id != 5 {
		t.Fatalf("token tốt bị từ chối: %v", err)
	}
	cases := map[string]string{
		"pack-typ":  a.token(t, 5, "pack", "bom-game", time.Minute),
		"wrong-aud": a.token(t, 5, "access", "bom-pack", time.Minute),
		"expired":   a.token(t, 5, "access", "bom-game", -time.Hour),
		"garbage":   "abc.def.ghi",
	}
	for name, tok := range cases {
		if _, err := a.v.accountID(tok); err == nil {
			t.Errorf("%s: phải bị từ chối", name)
		}
	}
	// alg none
	none := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"iss": "bom-account", "aud": "bom-game", "sub": "5", "typ": "access", "exp": time.Now().Add(time.Minute).Unix()})
	none.Header["kid"] = "k1"
	ns, _ := none.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if _, err := a.v.accountID(ns); err == nil {
		t.Error("alg none phải bị từ chối")
	}
}

func TestParsePublicKeys(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	spec := "k1:" + base64.StdEncoding.EncodeToString(pub)
	if keys, err := parsePublicKeys(spec); err != nil || len(keys) != 1 {
		t.Fatalf("parse lỗi: %v", err)
	}
	if _, err := parsePublicKeys(""); err == nil {
		t.Fatal("thiếu khóa phải báo lỗi")
	}
	if _, err := parsePublicKeys("k1:AAAA"); err == nil {
		t.Fatal("khóa sai độ dài phải báo lỗi")
	}
}

// ---------------------------------------------------------------- sảnh & phòng (không socket)

func drain(s *Session) []map[string]any {
	var out []map[string]any
	for {
		select {
		case b := <-s.out:
			var m map[string]any
			json.Unmarshal(b, &m)
			out = append(out, m)
		default:
			return out
		}
	}
}

func hasType(ms []map[string]any, typ string) bool {
	for _, m := range ms {
		if m["t"] == typ {
			return true
		}
	}
	return false
}

func TestHallPresenceAndChat(t *testing.T) {
	h := NewHub(1)
	a, b := NewSession(1, "An"), NewSession(2, "Binh")
	h.Connect(a)
	h.Connect(b)
	h.SetPos(a, 0.2, 0.3)
	for i := 0; i < 5; i++ {
		h.Tick(0.05)
	}
	if !hasType(drain(b), "hall") {
		t.Fatal("người B phải nhận snapshot sảnh")
	}
	now := time.Now()
	if err := h.Chat(a, "  xin chào\x00 ", now); err != nil {
		t.Fatal(err)
	}
	if err := h.Chat(a, "lần hai", now.Add(100*time.Millisecond)); err != errChatFast {
		t.Fatalf("chat quá nhanh phải bị chặn, được %v", err)
	}
	if err := h.Chat(a, "   ", now.Add(5*time.Second)); err != errEmptyChat {
		t.Fatalf("chat rỗng: %v", err)
	}
	got := drain(b)
	found := false
	for _, m := range got {
		if m["t"] == "chat" && m["text"] == "xin chào" {
			found = true
		}
	}
	if !found {
		t.Fatalf("B không nhận chat (đã loại ký tự điều khiển): %v", got)
	}
}

func TestRoomLifecycle(t *testing.T) {
	h := NewHub(2)
	host, p2, p3 := NewSession(1, "Host"), NewSession(2, "P2"), NewSession(3, "P3")
	h.Connect(host)
	h.Connect(p2)
	h.Connect(p3)

	code, err := h.CreateRoom(host, "Vui", "paint", "pipe_maze", 2)
	if err != nil || len(code) != 6 {
		t.Fatalf("tạo phòng: %v %q", err, code)
	}
	if _, err := h.CreateRoom(host, "", "paint", "pipe_maze", 2); err != errInRoom {
		t.Fatalf("đã ở phòng phải báo in_room: %v", err)
	}
	if _, err := h.CreateRoom(p2, "x", "BAD MODE", "m", 2); err != errBadRoom {
		t.Fatalf("mode sai: %v", err)
	}
	if _, err := h.CreateRoom(p2, "x", "paint", "m", 5); err != errBadRoom {
		t.Fatalf("quá 4 người phải bị từ chối: %v", err)
	}
	if err := h.JoinRoom(p2, code); err != nil {
		t.Fatal(err)
	}
	if err := h.JoinRoom(p3, code); err != errFull {
		t.Fatalf("phòng 2 chỗ đã đủ: %v", err)
	}
	if err := h.JoinRoom(p3, "999999"); err != errNotFound {
		t.Fatalf("mã sai: %v", err)
	}

	// Host rời: quyền chuyển cho người còn lại
	if err := h.LeaveRoom(host); err != nil {
		t.Fatal(err)
	}
	if h.rooms[code].Host != 2 {
		t.Fatalf("host phải chuyển sang 2, được %d", h.rooms[code].Host)
	}
	// Phòng trống thì xoá
	h.LeaveRoom(p2)
	if _, ok := h.rooms[code]; ok {
		t.Fatal("phòng trống phải bị xoá")
	}
}

func TestSingleSessionPerAccount(t *testing.T) {
	h := NewHub(3)
	old := NewSession(9, "A")
	h.Connect(old)
	code, _ := h.CreateRoom(old, "r", "paint", "m", 4)
	newer := NewSession(9, "A")
	h.Connect(newer)
	select {
	case <-old.Kicked():
	default:
		t.Fatal("phiên cũ phải bị ngắt")
	}
	if old.Room != nil {
		t.Fatal("phiên cũ phải rời phòng")
	}
	if h.rooms[code] != nil && len(h.rooms[code].Members) != 0 {
		t.Fatal("phiên cũ không được còn trong phòng")
	}
}

func TestMatchSync(t *testing.T) {
	h := NewHub(4)
	host, guest := NewSession(1, "Host"), NewSession(2, "G")
	h.Connect(host)
	h.Connect(guest)
	code, _ := h.CreateRoom(host, "t", "paint", "m", 4)
	h.JoinRoom(guest, code)

	if err := h.StartMatch(guest); err != errNotHost {
		t.Fatalf("không phải host không được bắt đầu: %v", err)
	}
	if err := h.Input(host, 0, 0); err != errNotInRoom {
		t.Fatalf("chưa chơi thì input bị từ chối: %v", err)
	}
	if err := h.StartMatch(host); err != nil {
		t.Fatal(err)
	}
	if err := h.StartMatch(host); err != errAlreadyLive {
		t.Fatalf("bắt đầu lần hai: %v", err)
	}
	if err := h.JoinRoom(NewSessionIn(h, 3, "Late"), code); err != errPlaying {
		t.Fatalf("vào phòng đang chơi: %v", err)
	}
	if err := h.Input(host, 2, 0); err != errBadInput {
		t.Fatalf("dx=2 phải bị từ chối: %v", err)
	}

	startX := h.rooms[code].match.players[1].X
	if err := h.Input(host, 1, 0); err != nil {
		t.Fatal(err)
	}
	h.Tick(0.5) // 0.5 giây * 4 ô/giây = 2 ô
	if got := h.rooms[code].match.players[1].X; got != startX+2 {
		t.Fatalf("server phải bước 2 ô, được %v -> %v", startX, got)
	}
	// Giới hạn bàn chơi
	h.Input(host, 1, 0)
	for i := 0; i < 100; i++ {
		h.Tick(0.1)
	}
	if x := h.rooms[code].match.players[1].X; x != matchW-1 {
		t.Fatalf("phải dừng ở mép bàn chơi, được %v", x)
	}

	// Khách nhận match_start và trạng thái
	ms := drain(guest)
	if !hasType(ms, "match_start") || !hasType(ms, "match") {
		t.Fatalf("khách phải nhận match_start và match: %d tin", len(ms))
	}
	// Rời giữa trận: trận vẫn chạy cho người còn lại
	h.LeaveRoom(guest)
	h.Tick(0.1)
	if _, ok := h.rooms[code]; !ok || !h.rooms[code].Playing {
		t.Fatal("host vẫn ở trận, phòng phải còn chạy")
	}
}

// NewSessionIn tạo phiên và đăng ký vào hub.
func NewSessionIn(h *Hub, id int64, name string) *Session {
	s := NewSession(id, name)
	h.Connect(s)
	return s
}

// ---------------------------------------------------------------- end-to-end qua WebSocket

func TestEndToEndTwoPlayersOneMatch(t *testing.T) {
	a := newTestAuth(t)
	ts, _ := startServer(t, a)
	base := "ws" + strings.TrimPrefix(ts.URL, "http")

	host := dialWS(t, base)
	host.sendJSON(t, map[string]any{"t": "auth", "token": a.token(t, 11, "access", "bom-game", time.Minute)})
	host.until(t, "welcome")

	guest := dialWS(t, base)
	guest.sendJSON(t, map[string]any{"t": "auth", "token": a.token(t, 12, "access", "bom-game", time.Minute)})
	guest.until(t, "welcome")

	host.sendJSON(t, map[string]any{"t": "room_create", "title": "Phòng thử", "mode": "paint", "map": "pipe_maze", "max": 4})
	room := host.until(t, "room")["room"].(map[string]any)
	code := room["code"].(string)

	guest.sendJSON(t, map[string]any{"t": "room_join", "code": code})
	gr := guest.until(t, "room")["room"].(map[string]any)
	if gr["code"] != code || gr["count"].(float64) != 2 {
		t.Fatalf("khách vào phòng sai: %v", gr)
	}
	hr := host.until(t, "room")["room"].(map[string]any)
	if hr["count"].(float64) != 2 {
		t.Fatalf("host phải thấy 2 người: %v", hr)
	}

	host.sendJSON(t, map[string]any{"t": "room_start"})
	ms := host.until(t, "match_start")
	if ms["room"] != code || len(ms["players"].([]any)) != 2 {
		t.Fatalf("match_start sai: %v", ms)
	}

	guest.sendJSON(t, map[string]any{"t": "input", "dx": -1, "dy": 0})
	// Chờ một khung trận mà khách đã đi về bên trái (x nhỏ hơn vị trí spawn)
	deadline := time.Now().Add(5 * time.Second)
	moved := false
	for !moved && time.Now().Before(deadline) {
		m := guest.until(t, "match")
		for _, p := range m["players"].([]any) {
			pm := p.(map[string]any)
			if pm["id"].(float64) == 12 && pm["x"].(float64) < spawns[1][0] {
				moved = true
			}
		}
	}
	if !moved {
		t.Fatal("server không đưa người chơi đi theo lệnh input")
	}

	// Sảnh: người ngoài phòng thấy người trong phòng
	outsider := dialWS(t, base)
	outsider.sendJSON(t, map[string]any{"t": "auth", "token": a.token(t, 13, "access", "bom-game", time.Minute)})
	outsider.until(t, "welcome")
	h := outsider.until(t, "hall")
	seen := 0
	for _, p := range h["players"].([]any) {
		if p.(map[string]any)["room"] == code {
			seen++
		}
	}
	if seen != 2 {
		t.Fatalf("sảnh phải thấy 2 người trong phòng %s, thấy %d", code, seen)
	}
}

func TestEndToEndBadJSONAndUnknownType(t *testing.T) {
	a := newTestAuth(t)
	ts, _ := startServer(t, a)
	base := "ws" + strings.TrimPrefix(ts.URL, "http")
	c := dialWS(t, base)
	c.sendJSON(t, map[string]any{"t": "auth", "token": a.token(t, 21, "access", "bom-game", time.Minute)})
	c.until(t, "welcome")
	c.sendMasked(t, opText, []byte("{nope"))
	if m := c.until(t, "error"); m["code"] != "bad_json" {
		t.Fatalf("muốn bad_json: %v", m)
	}
	c.sendJSON(t, map[string]any{"t": "xyz"})
	if m := c.until(t, "error"); m["code"] != "unknown_type" {
		t.Fatalf("muốn unknown_type: %v", m)
	}
	c.sendJSON(t, map[string]any{"t": "ping"})
	c.until(t, "pong")
}

func TestCleanText(t *testing.T) {
	if got := cleanText("  a\x01b  ", 10); got != "ab" {
		t.Fatalf("cleanText: %q", got)
	}
	if got := cleanText("ăâđêôơư", 3); got != "ăâđ" {
		t.Fatalf("cắt theo ký tự: %q", got)
	}
}

// Máy cũ (token cấp trước) bị đá thì nhận "replaced" và không nối lại được để đá ngược máy mới.
func TestOldDeviceCannotKickNewer(t *testing.T) {
	h := NewHub(1)
	t0 := time.Unix(1_800_000_000, 0)
	old := NewSession(9, "A")
	old.Issued = t0
	if !h.Connect(old) {
		t.Fatal("máy đầu tiên phải vào được")
	}
	newer := NewSession(9, "A")
	newer.Issued = t0.Add(time.Minute)
	if !h.Connect(newer) {
		t.Fatal("máy đăng nhập sau phải vào được")
	}
	if !h.Replaced(old) {
		t.Fatal("máy cũ phải được đánh dấu bị đăng nhập đè")
	}
	again := NewSession(9, "A")
	again.Issued = t0 // máy cũ tự nối lại bằng token cũ
	if h.Connect(again) {
		t.Fatal("token cũ không được nối lại")
	}
	select {
	case <-newer.Kicked():
		t.Fatal("máy mới không được bị đá")
	default:
	}
	same := NewSession(9, "A")
	same.Issued = newer.Issued // cùng máy mới nối lại (mất mạng) vẫn được
	if !h.Connect(same) {
		t.Fatal("nối lại bằng token hiện tại phải được")
	}
}

// Qua WebSocket thật: máy cũ phải nhận mã đóng 4001 (cả khi đang nối lẫn khi nối lại bằng token cũ).
func TestReplacedCloseCode(t *testing.T) {
	a := newTestAuth(t)
	ts, h := startServer(t, a)
	base := "ws" + strings.TrimPrefix(ts.URL, "http")
	wantClose := func(c *testClient, what string) {
		t.Helper()
		for {
			op, p, err := c.recv(3 * time.Second)
			if err != nil {
				t.Fatalf("%s: không nhận được khung đóng: %v", what, err)
			}
			if op == opClose {
				if len(p) < 2 || int(p[0])<<8|int(p[1]) != closeReplaced {
					t.Fatalf("%s: mã đóng sai: %v", what, p)
				}
				return
			}
		}
	}
	tok := a.token(t, 31, "access", "bom-game", time.Minute)
	old := dialWS(t, base)
	old.sendJSON(t, map[string]any{"t": "auth", "token": tok})
	old.until(t, "welcome")
	newer := dialWS(t, base)
	newer.sendJSON(t, map[string]any{"t": "auth", "token": tok})
	newer.until(t, "welcome")
	wantClose(old, "máy cũ đang nối")

	h.mu.Lock()
	h.latest[31] = time.Now().Add(time.Hour) // coi như máy mới có token mới hơn
	h.mu.Unlock()
	again := dialWS(t, base)
	again.sendJSON(t, map[string]any{"t": "auth", "token": tok})
	wantClose(again, "máy cũ nối lại")
}

func TestLookFiltered(t *testing.T) {
	h := NewHub(1)
	a := NewSession(1, "A")
	h.Connect(a)
	h.SetLook(a, map[string]string{"char": "giot", "hat": "hat_samurai", "bad key": "x", "wing": "<script>"})
	if a.Look["char"] != "giot" || a.Look["hat"] != "hat_samurai" || len(a.Look) != 2 {
		t.Fatalf("look lọc sai: %v", a.Look)
	}
	h.SetPos(a, 0.12345, 0.5)
	p := h.hallSnapshotLocked()["players"].([]map[string]any)[0]
	if p["x"].(float64) != 0.1235 || p["look"].(map[string]string)["char"] != "giot" {
		t.Fatalf("sảnh phải có vị trí 4 chữ số và ngoại hình: %v", p)
	}
}

type fakeEngine struct{ sent []map[string]any }

func (f *fakeEngine) Send(v any) error {
	b, _ := json.Marshal(v)
	var m map[string]any
	json.Unmarshal(b, &m)
	f.sent = append(f.sent, m)
	return nil
}

// Có matchd: bắt đầu trận gửi cấu hình theo chỗ, lệnh được lọc rồi chuyển, trạng thái phát cho cả phòng.
func TestNetMatchRelay(t *testing.T) {
	h := NewHub(1)
	eng := &fakeEngine{}
	h.SetEngine(eng)
	a, b := NewSession(1, "A"), NewSession(2, "B")
	h.Connect(a)
	h.Connect(b)
	code, err := h.CreateRoom(a, "r", "normal", "beach_1", 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.JoinRoom(b, code); err != nil {
		t.Fatal(err)
	}
	if err := h.StartMatch(a); err != nil {
		t.Fatal(err)
	}
	if len(eng.sent) != 1 || eng.sent[0]["t"] != "create" {
		t.Fatalf("phải gửi create cho matchd: %v", eng.sent)
	}
	ps := eng.sent[0]["cfg"].(map[string]any)["players"].([]any)
	if len(ps) != 2 || ps[1].(map[string]any)["name"] != "B" {
		t.Fatalf("cấu hình người chơi sai: %v", ps)
	}
	if err := h.MatchInput(b, map[string]any{"dir": "left", "bomb": true, "hack": 1, "bag": 99.0}); err != nil {
		t.Fatal(err)
	}
	in := eng.sent[1]
	inp := in["inp"].(map[string]any)
	if in["slot"].(float64) != 1 || inp["dir"] != "left" || inp["bomb"] != true || len(inp) != 2 {
		t.Fatalf("lệnh phải lọc và đúng chỗ: %v", in)
	}
	drain(a)
	drain(b)
	h.EngineState(h.rooms[code].mid, "AAAA")
	if !hasMsg(b, "mstate") {
		t.Fatal("người trong phòng phải nhận trạng thái trận")
	}
	h.EngineOver(h.rooms[code].mid, nil)
	if h.rooms[code].Playing {
		t.Fatal("hết trận: phòng về chờ")
	}
}

func hasMsg(s *Session, typ string) bool {
	for {
		select {
		case b := <-s.out:
			var m map[string]any
			json.Unmarshal(b, &m)
			if m["t"] == typ {
				return true
			}
		default:
			return false
		}
	}
}

// số thứ tự lệnh (n) đi qua bộ lọc; giá trị lạ bị bỏ
func TestInputSeq(t *testing.T) {
	for _, f := range []func(map[string]any) map[string]any{cleanInput, cleanWorldInput} {
		if out := f(map[string]any{"dir": "up", "n": 7.0}); out["n"] != 7 {
			t.Fatalf("n: %v", out)
		}
		for _, bad := range []any{-1.0, 0.0, 1.5, 2e9, "3", true} {
			if out := f(map[string]any{"n": bad}); len(out) != 0 {
				t.Fatalf("%v lọt: %v", bad, out)
			}
		}
	}
}

// Sẵn sàng: cả phòng (nhất là chủ phòng) phải thấy; rời phòng, đổi chủ, vào trận thì mất.
func TestRoomReady(t *testing.T) {
	h := NewHub(5)
	host, g := NewSession(1, "Host"), NewSession(2, "G")
	h.Connect(host)
	h.Connect(g)
	if err := h.SetReady(g, true); err != errNotInRoom {
		t.Fatalf("ngoài phòng: %v", err)
	}
	code, _ := h.CreateRoom(host, "t", "paint", "m", 4)
	h.JoinRoom(g, code)
	// tin "room" mới nhất mà s nhận: id -> sẵn sàng; nil = không có tin nào
	seen := func(s *Session) map[int64]bool {
		var out map[int64]bool
		for {
			select {
			case b := <-s.Out():
				var m struct {
					T    string `json:"t"`
					Room struct {
						Members []struct {
							ID    int64 `json:"id"`
							Ready bool  `json:"ready"`
						} `json:"members"`
					} `json:"room"`
				}
				if json.Unmarshal(b, &m) == nil && m.T == "room" {
					out = map[int64]bool{}
					for _, x := range m.Room.Members {
						out[x.ID] = x.Ready
					}
				}
			default:
				return out
			}
		}
	}
	if got := seen(host); got == nil || got[2] {
		t.Fatalf("mới vào phải là chưa sẵn sàng: %v", got)
	}
	h.SetReady(g, true)
	if got := seen(host); !got[2] {
		t.Fatalf("chủ phòng phải thấy người kia sẵn sàng: %v", got)
	}
	h.SetReady(g, true)
	h.SetReady(host, true)
	if got := seen(host); got != nil {
		t.Fatalf("không đổi gì thì không gửi lại: %v", got)
	}
	late := NewSessionIn(h, 3, "L")
	h.JoinRoom(late, code)
	if got := seen(late); !got[2] || got[3] || got[1] {
		t.Fatalf("người vào sau phải thấy đúng ai đã sẵn sàng: %v", got)
	}
	h.SetReady(g, false)
	if got := seen(host); got == nil || got[2] {
		t.Fatalf("bỏ sẵn sàng: %v", got)
	}
	h.SetReady(g, true)
	h.LeaveRoom(g)
	h.JoinRoom(g, code)
	if got := seen(host); got[2] {
		t.Fatal("rời phòng rồi vào lại thì phải bấm lại")
	}
	h.SetReady(g, true)
	h.SetReady(late, true)
	if err := h.StartMatch(host); err != nil {
		t.Fatal(err)
	}
	if got := seen(host); got[2] || got[3] {
		t.Fatalf("vào trận thì xoá sẵn sàng: %v", got)
	}
	if err := h.SetReady(g, true); err != errPlaying {
		t.Fatalf("đang chơi: %v", err)
	}
	r := h.rooms[code]
	r.Playing, r.match = false, nil
	h.SetReady(late, true)
	h.LeaveRoom(host) // late vào trước g -> thành chủ phòng
	if got := seen(g); r.Host != 3 || got[3] {
		t.Fatalf("chủ phòng mới không còn trạng thái sẵn sàng: host %d %v", r.Host, got)
	}
}

// tin loại typ mới nhất đang chờ của s (nil = không có); rút hết hàng chờ.
func lastMsg(s *Session, typ string) map[string]any {
	var out map[string]any
	for {
		select {
		case b := <-s.Out():
			var m map[string]any
			if json.Unmarshal(b, &m) == nil && m["t"] == typ {
				out = m
			}
		default:
			return out
		}
	}
}

func teamsIn(m map[string]any) map[int64]int {
	out := map[int64]int{}
	for _, x := range m["room"].(map[string]any)["members"].([]any) {
		p := x.(map[string]any)
		out[int64(p["id"].(float64))] = int(p["team"].(float64))
	}
	return out
}

// Chat trong phòng: cả phòng nhận, người ngoài không; giới hạn chữ và tốc độ.
func TestRoomChat(t *testing.T) {
	h := NewHub(6)
	host, g, out := NewSessionIn(h, 1, "Host"), NewSessionIn(h, 2, "G"), NewSessionIn(h, 3, "Out")
	now := time.Now()
	if err := h.RoomChat(g, "a", now); err != errNotInRoom {
		t.Fatalf("ngoài phòng: %v", err)
	}
	code, _ := h.CreateRoom(host, "t", "normal", "m", 4)
	h.JoinRoom(g, code)
	if err := h.RoomChat(g, " \n\t ", now); err != errEmptyChat {
		t.Fatalf("tin rỗng: %v", err)
	}
	if err := h.RoomChat(g, "  xin\x00 chào "+strings.Repeat("ạ", 300), now); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Session{host, g} {
		m := lastMsg(s, "room_chat")
		if m == nil || m["name"] != "G" || m["from"].(float64) != 2 {
			t.Fatalf("%s phải nhận chat: %v", s.Name, m)
		}
		if txt := m["text"].(string); !strings.HasPrefix(txt, "xin chào") || len([]rune(txt)) != maxChatRunes {
			t.Fatalf("chữ phải được lọc và cắt: %q", txt)
		}
	}
	if lastMsg(out, "room_chat") != nil {
		t.Fatal("người ngoài phòng không được nhận")
	}
	if err := h.RoomChat(g, "b", now.Add(chatInterval/2)); err != errChatFast {
		t.Fatalf("quá nhanh: %v", err)
	}
	if err := h.RoomChat(g, "b", now.Add(chatInterval)); err != nil {
		t.Fatal(err)
	}
}

// Chủ phòng đổi thông tin phòng: cả phòng thấy, trận dùng đúng giá trị mới; người khác và dữ liệu xấu bị từ chối.
func TestRoomSet(t *testing.T) {
	h := NewHub(7)
	eng := &fakeEngine{}
	h.SetEngine(eng)
	host, g, l := NewSessionIn(h, 1, "Host"), NewSessionIn(h, 2, "G"), NewSessionIn(h, 3, "L")
	if err := h.SetRoom(host, RoomSet{Map: "m2"}); err != errNotInRoom {
		t.Fatalf("ngoài phòng: %v", err)
	}
	code, _ := h.CreateRoom(host, "cũ", "normal", "m1", 4)
	h.JoinRoom(g, code)
	h.JoinRoom(l, code)
	r := h.rooms[code]
	if err := h.SetRoom(g, RoomSet{Map: "m2"}); err != errNotHost {
		t.Fatalf("không phải chủ: %v", err)
	}
	n := func(v int) *int { return &v }
	for _, c := range []RoomSet{{Mode: "Bad Mode"}, {Map: "../x"}, {Max: -1}, {Max: maxRoomSize + 1}, {World: n(-1)}, {World: n(3)}, {Title: "mới", Map: "A"}} {
		if err := h.SetRoom(host, c); err != errBadRoom {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	if err := h.SetRoom(host, RoomSet{Title: "mới", Max: 2}); err != errTooSmall {
		t.Fatalf("ít hơn số người đang có: %v", err)
	}
	if r.Title != "cũ" || r.Map != "m1" || r.Max != 4 {
		t.Fatalf("bị từ chối thì không được đổi gì: %+v", r)
	}
	lastMsg(g, "")
	if err := h.SetRoom(host, RoomSet{Title: " tên\x01 mới ", Mode: "super_cup", Map: "m2", Max: 3, World: n(2)}); err != nil {
		t.Fatal(err)
	}
	m := lastMsg(g, "room")
	if m == nil {
		t.Fatal("cả phòng phải được báo")
	}
	if x := m["room"].(map[string]any); x["title"] != "tên mới" || x["mode"] != "super_cup" || x["map"] != "m2" || x["max"].(float64) != 3 || x["world"].(float64) != 2 {
		t.Fatalf("thông tin mới: %v", x)
	}
	h.SetRoom(host, RoomSet{Mode: "super_cup", Map: "m2"})
	h.SetRoom(host, RoomSet{Title: "  "})
	if lastMsg(g, "room") != nil || r.Title != "tên mới" || r.World != 2 {
		t.Fatal("không đổi gì thì không gửi lại, mục trống thì giữ nguyên")
	}
	h.StartMatchOn(host, "m9") // phòng đã chọn bản đồ: bản đồ kèm theo bị bỏ qua
	cfg := eng.sent[len(eng.sent)-1]["cfg"].(map[string]any)
	if cfg["mode"] != "super_cup" || cfg["map_id"] != "m2" {
		t.Fatalf("trận phải dùng giá trị mới: %v", cfg)
	}
	if err := h.SetRoom(host, RoomSet{Map: "m3"}); err != errPlaying {
		t.Fatalf("đang chơi: %v", err)
	}
	h.EngineOver(r.mid, nil)
	h.SetRoom(host, RoomSet{Map: randomMap})
	if err := h.StartMatchOn(host, "../x"); err != errBadInput {
		t.Fatalf("bản đồ bốc sai kiểu: %v", err)
	}
	h.StartMatchOn(host, "m9")
	if cfg = eng.sent[len(eng.sent)-1]["cfg"].(map[string]any); cfg["map_id"] != "m9" || r.Map != randomMap {
		t.Fatalf("ngẫu nhiên: trận dùng bản đồ vừa bốc, phòng vẫn để ngẫu nhiên: %v %s", cfg, r.Map)
	}
}

// Đội: vào phòng nhận đội còn trống, tự đổi đội mình, cấu hình trận mang đúng đội.
func TestRoomTeam(t *testing.T) {
	h := NewHub(8)
	eng := &fakeEngine{}
	h.SetEngine(eng)
	host, g, l := NewSessionIn(h, 1, "Host"), NewSessionIn(h, 2, "G"), NewSessionIn(h, 3, "L")
	if err := h.SetTeam(g, 1); err != errNotInRoom {
		t.Fatalf("ngoài phòng: %v", err)
	}
	code, _ := h.CreateRoom(host, "t", "normal", "m", 4)
	h.JoinRoom(g, code)
	h.JoinRoom(l, code)
	if got := teamsIn(lastMsg(host, "room")); got[1] != 0 || got[2] != 1 || got[3] != 2 {
		t.Fatalf("mặc định mỗi người một đội: %v", got)
	}
	h.LeaveRoom(g)
	h.JoinRoom(g, code)
	if got := teamsIn(lastMsg(host, "room")); got[2] != 1 || got[3] != 2 {
		t.Fatalf("vào lại nhận đội còn trống, người khác giữ nguyên: %v", got)
	}
	for _, bad := range []int{-1, maxTeams} {
		if err := h.SetTeam(g, bad); err != errBadInput {
			t.Fatalf("đội %d: %v", bad, err)
		}
	}
	if err := h.SetTeam(g, 5); err != nil {
		t.Fatal(err)
	}
	if got := teamsIn(lastMsg(host, "room")); got[2] != 5 || got[1] != 0 || got[3] != 2 {
		t.Fatalf("chỉ đội của mình đổi: %v", got)
	}
	h.SetTeam(g, 5)
	if lastMsg(host, "room") != nil {
		t.Fatal("không đổi gì thì không gửi lại")
	}
	h.StartMatch(host)
	want := map[float64]float64{1: 0, 2: 5, 3: 2}
	for _, x := range eng.sent[len(eng.sent)-1]["cfg"].(map[string]any)["players"].([]any) {
		if p := x.(map[string]any); p["team"] != want[p["id"].(float64)] {
			t.Fatalf("đội trong cấu hình trận: %v", p)
		}
	}
	if err := h.SetTeam(g, 1); err != errPlaying {
		t.Fatalf("đang chơi: %v", err)
	}
	h.EngineOver(h.rooms[code].mid, nil)
	h.SetRoom(host, RoomSet{Mode: "super_cup"})
	got := teamsIn(lastMsg(g, "room"))
	seen := map[int]bool{got[1]: true, got[2]: true, got[3]: true}
	if !seen[0] || !seen[1] || !seen[2] {
		t.Fatalf("đổi chế độ thì chia lại đội: %v", got)
	}
}

// Vai Anh Hùng và ngoại hình đổi trong phòng: cả phòng thấy ngay, trận dùng đúng cái mới. Phòng 1 người tạo được.
func TestRoomRoleAndLook(t *testing.T) {
	h := NewHub(9)
	eng := &fakeEngine{}
	h.SetEngine(eng)
	host, g, solo := NewSessionIn(h, 1, "Host"), NewSessionIn(h, 2, "G"), NewSessionIn(h, 3, "S")
	c1, err := h.CreateRoom(solo, "t", "w_boss", "m", 1)
	if err != nil {
		t.Fatalf("phòng 1 người: %v", err)
	}
	if err := h.JoinRoom(g, c1); err != errFull {
		t.Fatalf("phòng 1 người đã đủ: %v", err)
	}
	if _, err := h.CreateRoom(g, "t", "hero", "m", 0); err != errBadRoom {
		t.Fatalf("0 người: %v", err)
	}
	if err := h.SetRole(g, "boss"); err != errBadInput {
		t.Fatalf("vai lạ: %v", err)
	}
	h.SetRole(g, "mage") // chọn trước khi vào phòng vẫn được giữ
	code, _ := h.CreateRoom(host, "t", "hero", "m", 4)
	h.JoinRoom(g, code)
	member := func(s *Session, id float64) map[string]any {
		m := lastMsg(s, "room")
		if m == nil {
			return nil
		}
		for _, x := range m["room"].(map[string]any)["members"].([]any) {
			if p := x.(map[string]any); p["id"] == id {
				return p
			}
		}
		return nil
	}
	if p := member(host, 2); p["role"] != "mage" {
		t.Fatalf("chủ phòng phải thấy vai: %v", p)
	}
	h.SetRole(g, "warrior")
	if p := member(host, 2); p == nil || p["role"] != "warrior" {
		t.Fatalf("đổi vai trong phòng: %v", p)
	}
	h.SetRole(g, "mage")
	lastMsg(host, "")
	h.SetLook(g, map[string]string{"char": "bazzi", "hat": "h1"})
	if p := member(host, 2); p == nil || p["char"] != "bazzi" || p["look"].(map[string]any)["hat"] != "h1" {
		t.Fatalf("đổi ngoại hình trong phòng: %v", p)
	}
	h.SetRole(g, "mage")
	h.SetLook(g, map[string]string{"char": "bazzi", "hat": "h1"})
	if member(host, 2) != nil {
		t.Fatal("không đổi gì thì không gửi lại")
	}
	h.StartMatch(host)
	ps := eng.sent[len(eng.sent)-1]["cfg"].(map[string]any)["players"].([]any)
	a, b := ps[0].(map[string]any), ps[1].(map[string]any)
	if a["role"] != "warrior" || b["role"] != "mage" || b["look"].(map[string]any)["char"] != "bazzi" {
		t.Fatalf("cấu hình trận: %v", ps)
	}
}

// Có cấu hình matchd nhưng matchd đang khởi động lại: báo no_engine, phòng giữ nguyên; nối lại thì bắt đầu được.
func TestStartWithoutEngine(t *testing.T) {
	h := NewHub(10)
	h.needEngine = true
	host, g := NewSessionIn(h, 1, "Host"), NewSessionIn(h, 2, "G")
	code, _ := h.CreateRoom(host, "t", "normal", "m", 4)
	h.JoinRoom(g, code)
	h.SetReady(g, true)
	lastMsg(g, "")
	if err := h.StartMatch(host); err != errNoEngine {
		t.Fatalf("chưa có matchd: %v", err)
	}
	r := h.rooms[code]
	if r.Playing || r.match != nil || !r.ready[2] || lastMsg(g, "match_start") != nil {
		t.Fatalf("phòng phải giữ nguyên: %+v", r)
	}
	h.SetEngine(&fakeEngine{})
	if err := h.StartMatch(host); err != nil || !r.Playing {
		t.Fatalf("matchd nối lại: %v", err)
	}
}
