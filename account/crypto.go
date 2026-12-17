package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Mật khẩu: argon2id(HMAC(PASSWORD_PEPPER, mật khẩu), salt 16 byte). Tham số OWASP (19 MiB, 2 vòng, 1 luồng).
// Đổi tham số thì mật khẩu cũ vẫn kiểm tra được (tham số nằm trong chuỗi băm) và được băm lại ở lần đăng nhập sau.
const (
	argonTime    = 2
	argonMemory  = 19 * 1024
	argonThreads = 1
	argonKeyLen  = 32
	argonSaltLen = 16
)

var argonParams = fmt.Sprintf("m=%d,t=%d,p=%d", argonMemory, argonTime, argonThreads)

// argonSlots giới hạn số lần băm argon2id chạy cùng lúc (mỗi lần ~19 MiB RAM): dồn dập đăng nhập không làm hết RAM.
var argonSlots = make(chan struct{}, 8)

func argonKey(pw, salt []byte, t, m uint32, p uint8, n uint32) []byte {
	argonSlots <- struct{}{}
	defer func() { <-argonSlots }()
	return argon2.IDKey(pw, salt, t, m, p, n)
}

func (k *keyring) hashPassword(pw string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argonKey(k.peppered(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=19$%s$%s$%s", argonParams, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// checkPassword so sánh thời gian hằng. needRehash = true khi chuỗi băm dùng tham số cũ.
func (k *keyring) checkPassword(pw, encoded string) (ok, needRehash bool) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, false
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false, false
	}
	// Chặn chuỗi băm bị sửa trong DB làm server tốn RAM/CPU vô hạn.
	if m > 256*1024 || t > 10 || p > 8 {
		return false, false
	}
	b64 := base64.RawStdEncoding
	salt, err1 := b64.DecodeString(parts[4])
	want, err2 := b64.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false, false
	}
	got := argonKey(k.peppered(pw), salt, t, m, p, uint32(len(want)))
	ok = subtle.ConstantTimeCompare(got, want) == 1
	return ok, ok && parts[3] != argonParams
}

// burnPasswordCheck tốn đúng thời gian 1 lần kiểm tra — dùng khi tài khoản không tồn tại (chống dò tên qua thời gian).
func (k *keyring) burnPasswordCheck(pw string) {
	argonKey(k.peppered(pw), make([]byte, argonSaltLen), argonTime, argonMemory, argonThreads, argonKeyLen)
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
