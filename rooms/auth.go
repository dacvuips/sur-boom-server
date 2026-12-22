package main

// Xác thực access token do server tài khoản (account/) phát. Server phòng chỉ giữ KHÓA CÔNG KHAI — không ký được token.

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var errUnauthorized = errors.New("unauthorized")

// parsePublicKeys đọc "kid1:base64,kid2:base64" (cùng định dạng JWT_PUBLIC_KEYS của account).
func parsePublicKeys(spec string) (map[string]ed25519.PublicKey, error) {
	keys := map[string]ed25519.PublicKey{}
	for _, item := range strings.Split(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		kid, b64, ok := strings.Cut(item, ":")
		if !ok {
			return nil, fmt.Errorf("khóa %q thiếu dạng kid:base64", kid)
		}
		pub, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("khóa %q không hợp lệ", kid)
		}
		keys[kid] = pub
	}
	if len(keys) == 0 {
		return nil, errors.New("thiếu JWT_PUBLIC_KEYS")
	}
	return keys, nil
}

type verifier struct {
	keys     map[string]ed25519.PublicKey
	issuer   string
	audience string
}

// accountID kiểm tra chữ ký (EdDSA, theo kid), iss, aud, typ = "access", hạn; trả id tài khoản.
func (v verifier) accountID(tok string) (int64, error) {
	id, _, err := v.access(tok)
	return id, err
}

// access như accountID, trả thêm thời điểm cấp token (iat) để biết máy nào đăng nhập sau.
func (v verifier) access(tok string) (int64, time.Time, error) {
	t, err := jwt.Parse(tok, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if pub, ok := v.keys[kid]; ok {
			return pub, nil
		}
		return nil, errUnauthorized
	},
		jwt.WithValidMethods([]string{"EdDSA"}),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(v.audience),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt())
	if err != nil || !t.Valid {
		return 0, time.Time{}, errUnauthorized
	}
	claims, _ := t.Claims.(jwt.MapClaims)
	if claims["typ"] != "access" {
		return 0, time.Time{}, errUnauthorized
	}
	sub, _ := claims["sub"].(string)
	id, err := strconv.ParseInt(sub, 10, 64)
	if err != nil || id <= 0 {
		return 0, time.Time{}, errUnauthorized
	}
	var iat time.Time
	if d, err := claims.GetIssuedAt(); err == nil && d != nil {
		iat = d.Time
	}
	return id, iat, nil
}
