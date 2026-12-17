package main

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log"
	"strings"
)

// Khóa bí mật — CHỈ đọc từ biến môi trường / Docker secrets, không bao giờ nằm trong code, database hay client.
//
//	JWT_PRIVATE_KEY   seed Ed25519 (32 byte, base64) để KÝ access token + token tải gói. Chỉ server này có.
//	JWT_KID           mã của khóa đang ký (header "kid").
//	JWT_PUBLIC_KEYS   (tùy chọn) khóa công khai cũ còn chấp nhận khi đổi khóa: "kid1:base64,kid2:base64".
//	PASSWORD_PEPPER   trộn vào mật khẩu trước argon2id — lộ database vẫn không dò được mật khẩu.
//	TOKEN_HMAC_KEY    HMAC cho refresh token lưu trong database.
//
// Khóa KÝ MANIFEST (RSA) không nằm ở đây: chỉ máy build (GitHub Actions secret) có, server chỉ phát lại file đã ký.
type keyring struct {
	signKID  string
	signKey  ed25519.PrivateKey
	verify   map[string]ed25519.PublicKey
	pepper   []byte
	tokenKey []byte
}

func loadKeyring() *keyring {
	k := &keyring{verify: map[string]ed25519.PublicKey{}}
	seed := mustSecret("JWT_PRIVATE_KEY", 32)
	if len(seed) != ed25519.SeedSize {
		log.Fatalf("JWT_PRIVATE_KEY phải là đúng %d byte (base64) — tạo bằng: account genkeys", ed25519.SeedSize)
	}
	k.signKey = ed25519.NewKeyFromSeed(seed)
	k.signKID = env("JWT_KID", "")
	if k.signKID == "" {
		log.Fatal("thiếu JWT_KID")
	}
	k.verify[k.signKID] = k.signKey.Public().(ed25519.PublicKey)
	for _, item := range strings.Split(env("JWT_PUBLIC_KEYS", ""), ",") {
		kid, b64, ok := strings.Cut(strings.TrimSpace(item), ":")
		if !ok {
			continue
		}
		pub, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			log.Fatalf("JWT_PUBLIC_KEYS: khóa %q không hợp lệ", kid)
		}
		k.verify[kid] = pub
	}
	k.pepper = mustSecret("PASSWORD_PEPPER", 32)
	k.tokenKey = mustSecret("TOKEN_HMAC_KEY", 32)
	return k
}

// mustSecret đọc khóa base64; thiếu, quá ngắn hoặc còn là giá trị mẫu thì dừng server (không chạy với khóa yếu).
func mustSecret(name string, minLen int) []byte {
	v := env(name, "")
	if v == "" || strings.HasPrefix(v, "DOI_") {
		log.Fatalf("thiếu biến môi trường %s — tạo bằng: account genkeys", name)
	}
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil || len(b) < minLen {
		log.Fatalf("%s phải là base64 của ít nhất %d byte ngẫu nhiên", name, minLen)
	}
	return b
}

// tokenHash: HMAC-SHA256 của refresh token. Lộ database cũng không dùng lại được token.
func (k *keyring) tokenHash(s string) []byte {
	m := hmac.New(sha256.New, k.tokenKey)
	m.Write([]byte(s))
	return m.Sum(nil)
}

func (k *keyring) peppered(pw string) []byte {
	m := hmac.New(sha256.New, k.pepper)
	m.Write([]byte(pw))
	return m.Sum(nil)
}

// genKeys in ra bộ khóa mới (lệnh: account genkeys).
func genKeys() {
	rnd := func(n int) string {
		b := make([]byte, n)
		if _, err := rand.Read(b); err != nil {
			log.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(b)
	}
	kid := make([]byte, 4)
	rand.Read(kid)
	fmt.Printf("JWT_KID=k%x\n", kid)
	fmt.Printf("JWT_PRIVATE_KEY=%s\n", rnd(ed25519.SeedSize))
	fmt.Printf("PASSWORD_PEPPER=%s\n", rnd(32))
	fmt.Printf("TOKEN_HMAC_KEY=%s\n", rnd(32))
	fmt.Printf("DB_PASSWORD=%s\n", strings.NewReplacer("+", "", "/", "", "=", "").Replace(rnd(24)))
}
