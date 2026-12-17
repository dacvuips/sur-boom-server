package main

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Phát bản cài game (APK launcher + bản Web):
//   GET  /v1/client/manifest       manifest.json, kèm header X-Manifest-Signature = chữ ký RSA-SHA256 (base64) do
//                                  máy build ký (tools/build_client_update.py). Game kiểm chữ ký bằng khóa công khai
//                                  có sẵn trong game -> server/CDN bị chiếm cũng không đưa được gói lạ cho người chơi.
//   POST /v1/client/pack-token     (cần đăng nhập) token ngắn hạn để tải gói nội dung.
//   GET  /internal/authz/pack      Caddy forward_auth hỏi trước khi phát /client/files/<gói>: gói core-*.pck công
//                                  khai (cần để hiện màn đăng nhập), gói còn lại phải có token tải gói hợp lệ.
// File .pck do Caddy phát thẳng từ đĩa (sendfile, Range, cache bất biến) — server không phải chép dữ liệu lớn.

var packFileRe = regexp.MustCompile(`^/client/files/[a-z0-9_-]{1,64}\.pck$`)

// manifestCache: đọc manifest + chữ ký 1 lần mỗi giây tối đa (manifest bị hỏi mỗi lần mở app).
type manifestCache struct {
	mu   sync.Mutex
	at   time.Time
	data []byte
	sig  string
	err  error
}

func (c *manifestCache) get(dir string) ([]byte, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) < time.Second {
		return c.data, c.sig, c.err
	}
	c.at = time.Now()
	c.data, c.err = os.ReadFile(filepath.Join(dir, "manifest.json"))
	sig, err := os.ReadFile(filepath.Join(dir, "manifest.json.sig"))
	if c.err == nil && err != nil {
		c.err = err // manifest chưa ký -> coi như chưa có bản cài (client sẽ từ chối manifest không chữ ký)
	}
	c.sig = strings.TrimSpace(string(sig))
	return c.data, c.sig, c.err
}

func (s *server) handleClientManifest(w http.ResponseWriter, r *http.Request) error {
	data, sig, err := s.manifest.get(s.cfg.ClientDir)
	if err != nil {
		return newErr(http.StatusServiceUnavailable, "no_client_build", "Máy chủ chưa có bản cài đặt game")
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Manifest-Signature", sig)
	_, err = w.Write(data)
	return err
}

func (s *server) handlePackToken(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	tok, err := s.signToken(a, "pack", s.cfg.PackAudience, s.cfg.PackTTL)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"token": tok, "expires_in": int(s.cfg.PackTTL.Seconds())})
}

// handlePackAuthz: chỉ kiểm chữ ký + hạn token (không chạm database) để mỗi lần tải tiếp (Range) thật nhanh.
// Tài khoản bị khóa vẫn tải được tới khi token hết hạn (tối đa PACK_TTL) — chấp nhận được vì gói không chứa dữ liệu riêng.
func (s *server) handlePackAuthz(w http.ResponseWriter, r *http.Request) {
	uri := r.Header.Get("X-Forwarded-Uri")
	if i := strings.IndexByte(uri, '?'); i >= 0 {
		uri = uri[:i]
	}
	if !packFileRe.MatchString(uri) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if strings.HasPrefix(uri, "/client/files/core-") {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	tok := bearer(r)
	if tok == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if _, _, err := s.parseToken(tok, "pack", s.cfg.PackAudience); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
