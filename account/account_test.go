package main

import (
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func testServer() *server {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	key := ed25519.NewKeyFromSeed(seed)
	k := &keyring{signKID: "t1", signKey: key, verify: map[string]ed25519.PublicKey{"t1": key.Public().(ed25519.PublicKey)},
		pepper: []byte("pepper-pepper-pepper-pepper-1234"), tokenKey: []byte("hmac-hmac-hmac-hmac-hmac-hmac-12")}
	return &server{keys: k, cfg: Config{JWTIssuer: "bom-account", JWTAudience: "bom-game", PackAudience: "bom-pack",
		AccessTTL: time.Minute, PackTTL: time.Minute}}
}

func TestPasswordHash(t *testing.T) {
	s := testServer()
	h, err := s.keys.hashPassword("mat-khau-dai")
	if err != nil {
		t.Fatal(err)
	}
	if ok, re := s.keys.checkPassword("mat-khau-dai", h); !ok || re {
		t.Fatalf("mật khẩu đúng bị từ chối (ok=%v rehash=%v)", ok, re)
	}
	if ok, _ := s.keys.checkPassword("sai", h); ok {
		t.Fatal("mật khẩu sai được chấp nhận")
	}
	// Tham số khổng lồ (DB bị sửa) không được chạy.
	bad := strings.Replace(h, "m=19456", "m=99999999", 1)
	if ok, _ := s.keys.checkPassword("mat-khau-dai", bad); ok {
		t.Fatal("chấp nhận tham số argon2 bất thường")
	}
}

func TestTokenAudienceSeparation(t *testing.T) {
	s := testServer()
	a := accountRow{ID: 42, Username: "abc"}
	access, _ := s.signToken(a, "access", "bom-game", time.Minute)
	pack, _ := s.signToken(a, "pack", "bom-pack", time.Minute)
	if id, _, err := s.parseToken(access, "access", "bom-game"); err != nil || id != 42 {
		t.Fatalf("access token hợp lệ bị từ chối: %v", err)
	}
	if _, _, err := s.parseToken(pack, "access", "bom-game"); err == nil {
		t.Fatal("token tải gói dùng được làm access token")
	}
	if _, _, err := s.parseToken(access, "pack", "bom-pack"); err == nil {
		t.Fatal("access token dùng được để tải gói")
	}
	// alg HS256 ký bằng chính khóa công khai (tấn công đổi thuật toán) phải bị từ chối.
	forged := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iss": "bom-account", "aud": "bom-game", "sub": "1",
		"typ": "access", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()})
	forged.Header["kid"] = "t1"
	f, _ := forged.SignedString([]byte(s.keys.verify["t1"]))
	if _, _, err := s.parseToken(f, "access", "bom-game"); err == nil {
		t.Fatal("chấp nhận token HS256 giả")
	}
	expired, _ := s.signToken(a, "access", "bom-game", -time.Hour)
	if _, _, err := s.parseToken(expired, "access", "bom-game"); err == nil {
		t.Fatal("chấp nhận token hết hạn")
	}
}

func TestPackAuthz(t *testing.T) {
	s := testServer()
	pack, _ := s.signToken(accountRow{ID: 1}, "pack", "bom-pack", time.Minute)
	access, _ := s.signToken(accountRow{ID: 1}, "access", "bom-game", time.Minute)
	cases := []struct {
		uri, tok string
		want     int
	}{
		{"/client/files/core-abc123.pck", "", 204},
		{"/client/files/art_hd-abc123.pck", "", 401},
		{"/client/files/art_hd-abc123.pck", access, 401},
		{"/client/files/art_hd-abc123.pck", pack, 204},
		{"/client/files/art_hd-abc123.pck?x=1", pack, 204},
		{"/client/files/../secrets/x.pck", pack, 404},
		{"/client/files/core-x.json", "", 404},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/internal/authz/pack", nil)
		r.Header.Set("X-Forwarded-Uri", c.uri)
		if c.tok != "" {
			r.Header.Set("Authorization", "Bearer "+c.tok)
		}
		w := httptest.NewRecorder()
		s.handlePackAuthz(w, r)
		if w.Code != c.want {
			t.Errorf("%s token=%v: %d, muốn %d", c.uri, c.tok != "", w.Code, c.want)
		}
	}
}

func TestGuardProfile(t *testing.T) {
	old := map[string]any{"coins": 1000.0, "xu": 10.0, "cash": 50.0, "level": 5.0, "rp": 1200.0, "owned": []any{"a"}}
	// Lưu bình thường sau 2 phút: giữ nguyên.
	sent := map[string]any{"coins": 2500.0, "xu": 20.0, "cash": 40.0, "level": 6.0, "rp": 1230.0, "owned": []any{"a", "b"}}
	out, vs := guardProfile(old, sent, 2*time.Minute, false)
	if len(vs) != 0 || out["coins"] != int64(2500) || out["cash"] != int64(40) {
		t.Fatalf("lưu hợp lệ bị cắt: %v %v", vs, out)
	}
	// Tự cộng Coin, 💧 khổng lồ, cấp tối đa, số âm, chuỗi: bị cắt.
	sent = map[string]any{"coins": 9e8, "xu": -5.0, "cash": 99999.0, "level": 720.0, "rp": "x"}
	out, vs = guardProfile(old, sent, 0, false)
	if out["cash"] != int64(50) || out["coins"] != int64(3000) || out["xu"] != int64(10) || out["level"] != int64(8) || out["rp"] != int64(1200) {
		t.Fatalf("không cắt đúng: %v", out)
	}
	if len(vs) != 5 {
		t.Fatalf("muốn 5 vi phạm, có %d: %v", len(vs), vs)
	}
	// Bỏ trường cash để xoá giới hạn: server giữ giá trị cũ.
	out, _ = guardProfile(old, map[string]any{"coins": 1000.0}, time.Minute, false)
	if out["cash"] != int64(50) {
		t.Fatalf("mất cash khi game không gửi: %v", out["cash"])
	}
	// GM không bị kiểm tra.
	out, vs = guardProfile(old, map[string]any{"coins": 9e8}, 0, true)
	if len(vs) != 0 || out["coins"] != 9e8 {
		t.Fatal("GM bị cắt")
	}
}

func TestCheckNickname(t *testing.T) {
	for _, ok := range []string{"Giọt Nước", "ab", "Bé_Bỏng99"} {
		if checkNickname(ok) != nil {
			t.Errorf("%q bị từ chối", ok)
		}
	}
	for _, bad := range []string{"a", " ab", "ab ", "a  b", "<script>", "quá-dài-quá-dài-quá-dài", "a​b"} {
		if checkNickname(bad) == nil {
			t.Errorf("%q được chấp nhận", bad)
		}
	}
}

func TestSecurityHeaders(t *testing.T) {
	h := securityHeaders(cors([]string{"https://play.example"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	r := httptest.NewRequest("OPTIONS", "/v1/auth/login", nil)
	r.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("CORS cho tên miền lạ")
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("thiếu header bảo mật")
	}
}
