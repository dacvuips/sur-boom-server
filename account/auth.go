package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	errBadCredentials = newErr(http.StatusUnauthorized, "bad_credentials", "Sai tài khoản hoặc mật khẩu")
	errBanned         = newErr(http.StatusForbidden, "banned", "Tài khoản đã bị khóa")
	errUsernameTaken  = newErr(http.StatusConflict, "username_taken", "Tài khoản đã tồn tại")
	errNicknameTaken  = newErr(http.StatusConflict, "nickname_taken", "Biệt danh đã có người dùng")
	errBadUsername    = newErr(http.StatusBadRequest, "bad_username", "Tài khoản 3–20 ký tự: chữ, số, dấu _")
	errBadPassword    = newErr(http.StatusBadRequest, "bad_password", "Mật khẩu 8–72 ký tự")
	errBadNickname    = newErr(http.StatusBadRequest, "bad_nickname", "Biệt danh 2–16 ký tự: chữ, số, khoảng trắng, dấu _")
	errBadCharacter   = newErr(http.StatusBadRequest, "bad_character", "Nhân vật không hợp lệ")
)

var (
	usernameRe  = regexp.MustCompile(`^[a-z0-9_]{3,20}$`)
	characterRe = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
)

// Số phiên (thiết bị) đăng nhập cùng lúc tối đa của 1 tài khoản; đăng nhập thêm thì phiên cũ nhất bị thu hồi.
const maxSessions = 5 // số phiên làm mới tối đa (đăng nhập mới luôn đá hết phiên cũ — xem issue)

type accountRow struct {
	ID                int64
	Username          string
	PasswordHash      string
	Nickname          *string
	Character         string
	Status            string
	PasswordChangedAt time.Time
	SessionEpoch      time.Time
}

type accountView struct {
	Username  string `json:"username"`
	Nickname  string `json:"nickname"`
	Character string `json:"character"`
	GM        bool   `json:"gm"`
}

type sessionResp struct {
	AccessToken  string      `json:"access_token"`
	RefreshToken string      `json:"refresh_token"`
	ExpiresIn    int         `json:"expires_in"`
	Account      accountView `json:"account"`
}

const accountCols = `id, username, password_hash, nickname, character, status, password_changed_at, session_epoch`

func scanAccount(row pgx.Row) (accountRow, error) {
	var a accountRow
	err := row.Scan(&a.ID, &a.Username, &a.PasswordHash, &a.Nickname, &a.Character, &a.Status, &a.PasswordChangedAt, &a.SessionEpoch)
	return a, err
}

func (s *server) accountByName(ctx context.Context, username string) (accountRow, error) {
	return scanAccount(s.db.QueryRow(ctx, `SELECT `+accountCols+` FROM accounts WHERE username=$1`, username))
}

func (s *server) accountByID(ctx context.Context, id int64) (accountRow, error) {
	return scanAccount(s.db.QueryRow(ctx, `SELECT `+accountCols+` FROM accounts WHERE id=$1`, id))
}

func (s *server) isGM(a accountRow) bool { return slices.Contains(s.cfg.GMAccounts, a.Username) }

func (s *server) view(a accountRow) accountView {
	v := accountView{Username: a.Username, Character: a.Character, GM: s.isGM(a)}
	if a.Nickname != nil {
		v.Nickname = *a.Nickname
	}
	return v
}

func normUsername(u string) string { return strings.ToLower(strings.TrimSpace(u)) }

func checkPassword(p string) error {
	// argon2 chỉ dùng HMAC của mật khẩu nên không giới hạn bởi 72 byte như bcrypt — giới hạn để chặn gửi chuỗi khổng lồ.
	if n := utf8.RuneCountInString(p); n < 8 || n > 72 {
		return errBadPassword
	}
	return nil
}

func checkNickname(n string) error {
	c := utf8.RuneCountInString(n)
	if c < 2 || c > 16 || strings.TrimSpace(n) != n || strings.Contains(n, "  ") {
		return errBadNickname
	}
	for _, r := range n {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '_') {
			return errBadNickname
		}
	}
	return nil
}

// ---------------------------------------------------------------- token

// signToken ký JWT Ed25519. typ phân biệt access / pack; aud khác nhau nên không dùng lẫn được.
func (s *server) signToken(a accountRow, typ, aud string, ttl time.Duration) (string, error) {
	now := time.Now()
	t := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"iss": s.cfg.JWTIssuer,
		"aud": aud,
		"sub": strconv.FormatInt(a.ID, 10),
		"typ": typ,
		"iat": now.Unix(),
		"nbf": now.Unix(),
		"exp": now.Add(ttl).Unix(),
	})
	t.Header["kid"] = s.keys.signKID
	return t.SignedString(s.keys.signKey)
}

// parseToken kiểm tra chữ ký theo kid, thuật toán (chỉ EdDSA — chặn "alg: none"/HS256), iss, aud, typ, hạn.
func (s *server) parseToken(tok, typ, aud string) (id int64, issuedAt time.Time, err error) {
	t, err := jwt.Parse(tok, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if pub, ok := s.keys.verify[kid]; ok {
			return pub, nil
		}
		return nil, errUnauthorized
	},
		jwt.WithValidMethods([]string{"EdDSA"}),
		jwt.WithIssuer(s.cfg.JWTIssuer),
		jwt.WithAudience(aud),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(30*time.Second))
	if err != nil {
		return 0, time.Time{}, errUnauthorized
	}
	claims, _ := t.Claims.(jwt.MapClaims)
	if claims["typ"] != typ {
		return 0, time.Time{}, errUnauthorized
	}
	sub, _ := claims["sub"].(string)
	id, err = strconv.ParseInt(sub, 10, 64)
	if err != nil {
		return 0, time.Time{}, errUnauthorized
	}
	iat, err := claims.GetIssuedAt()
	if err != nil || iat == nil {
		return 0, time.Time{}, errUnauthorized
	}
	return id, iat.Time, nil
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(h, "Bearer ")
}

// requireAccount đọc "Authorization: Bearer <access>", nạp tài khoản, kiểm tra khóa và đổi mật khẩu.
func (s *server) requireAccount(r *http.Request) (accountRow, error) {
	tok := bearer(r)
	if tok == "" {
		return accountRow{}, errUnauthorized
	}
	id, issuedAt, err := s.parseToken(tok, "access", s.cfg.JWTAudience)
	if err != nil {
		return accountRow{}, err
	}
	if !s.apiRL.allow(strconv.FormatInt(id, 10)) { // trước khi hỏi database
		return accountRow{}, errRateLimited
	}
	a, err := s.accountByID(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return accountRow{}, errUnauthorized
	}
	if err != nil {
		return accountRow{}, err
	}
	// Đổi mật khẩu -> mọi access token cấp trước đó hết hiệu lực (iat chính xác tới giây).
	if issuedAt.Before(a.SessionEpoch.Truncate(time.Second)) { // đăng nhập ở máy khác sau khi token này được cấp
		return accountRow{}, errUnauthorized
	}
	if issuedAt.Before(a.PasswordChangedAt.Truncate(time.Second)) {
		return accountRow{}, errUnauthorized
	}
	if a.Status != "active" {
		return accountRow{}, errBanned
	}
	return a, nil
}

// issue tạo phiên mới: refresh token (lưu HMAC) + access token. Giữ tối đa maxSessions phiên còn hiệu lực.
// issue cấp phiên mới. login = true (đăng nhập / đăng ký): một tài khoản chỉ chơi trên một máy —
// mọi phiên và access token cũ bị huỷ. Phiên bị xoá (không đánh dấu thu hồi) để máy cũ không bị coi là
// "tái sử dụng refresh token" (dấu hiệu bị đánh cắp) và làm thu hồi cả phiên máy mới.
func (s *server) issue(ctx context.Context, a accountRow, r *http.Request, login bool) (sessionResp, error) {
	refresh, err := randomToken()
	if err != nil {
		return sessionResp{}, err
	}
	ip := clientIP(r, s.cfg.TrustProxy)
	now := time.Now()
	if _, err = s.db.Exec(ctx, `INSERT INTO sessions(account_id, token_hash, expires_at, ip, user_agent) VALUES ($1,$2,$3,$4,$5)`,
		a.ID, s.keys.tokenHash(refresh), now.Add(s.cfg.RefreshTTL), ip, userAgent(r)); err != nil {
		return sessionResp{}, err
	}
	if login {
		if _, err := s.db.Exec(ctx, `UPDATE accounts SET session_epoch=$2 WHERE id=$1`, a.ID, now); err != nil {
			return sessionResp{}, err
		}
		_, _ = s.db.Exec(ctx, `DELETE FROM sessions WHERE account_id=$1 AND token_hash<>$2`, a.ID, s.keys.tokenHash(refresh))
	}
	_, _ = s.db.Exec(ctx, `UPDATE sessions SET revoked_at=now() WHERE id IN (
		SELECT id FROM sessions WHERE account_id=$1 AND revoked_at IS NULL AND expires_at > now()
		ORDER BY created_at DESC OFFSET $2)`, a.ID, maxSessions)
	access, err := s.signToken(a, "access", s.cfg.JWTAudience, s.cfg.AccessTTL)
	if err != nil {
		return sessionResp{}, err
	}
	return sessionResp{AccessToken: access, RefreshToken: refresh, ExpiresIn: int(s.cfg.AccessTTL.Seconds()), Account: s.view(a)}, nil
}

func (s *server) logLogin(ctx context.Context, id int64, ok bool, method string, r *http.Request) {
	ip := clientIP(r, s.cfg.TrustProxy)
	if _, err := s.db.Exec(ctx, `INSERT INTO login_history(account_id, ok, method, ip, user_agent) VALUES ($1,$2,$3,$4,$5)`,
		id, ok, method, ip, userAgent(r)); err != nil {
		log.Printf("login_history: %v", err)
	}
	if ok {
		s.db.Exec(ctx, `UPDATE accounts SET last_login_at=now(), last_login_ip=$2 WHERE id=$1`, id, ip)
	}
}

func (s *server) limitIP(r *http.Request) error {
	if !s.ipRL.allow(clientIP(r, s.cfg.TrustProxy)) {
		return errRateLimited
	}
	return nil
}

// ---------------------------------------------------------------- handlers

type credReq struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *server) handleRegister(w http.ResponseWriter, r *http.Request) error {
	if err := s.limitIP(r); err != nil {
		return err
	}
	// Đăng ký tốn argon2 + tạo tài khoản: chặn chặt hơn đăng nhập (chống tạo hàng loạt tài khoản rác từ 1 IP).
	if !s.regRL.allow(clientIP(r, s.cfg.TrustProxy)) {
		return errRateLimited
	}
	var req credReq
	if err := readJSON(r, &req, 4<<10); err != nil {
		return err
	}
	u := normUsername(req.Username)
	if !usernameRe.MatchString(u) {
		return errBadUsername
	}
	if err := checkPassword(req.Password); err != nil {
		return err
	}
	hash, err := s.keys.hashPassword(req.Password)
	if err != nil {
		return err
	}
	a, err := scanAccount(s.db.QueryRow(r.Context(),
		`INSERT INTO accounts(username, password_hash, created_ip) VALUES ($1,$2,$3) RETURNING `+accountCols,
		u, hash, clientIP(r, s.cfg.TrustProxy)))
	if isUniqueViolation(err) {
		return errUsernameTaken
	}
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(r.Context(), `INSERT INTO profiles(account_id) VALUES ($1)`, a.ID); err != nil {
		return err
	}
	s.logLogin(r.Context(), a.ID, true, "password", r)
	resp, err := s.issue(r.Context(), a, r, true)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, resp)
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) error {
	if err := s.limitIP(r); err != nil {
		return err
	}
	var req credReq
	if err := readJSON(r, &req, 4<<10); err != nil {
		return err
	}
	u := normUsername(req.Username)
	if !usernameRe.MatchString(u) || len(req.Password) > 256 {
		return errBadCredentials
	}
	// Chống dò mật khẩu 1 tài khoản từ nhiều IP: giới hạn theo tên tài khoản.
	if !s.userRL.allow(u) {
		return errRateLimited
	}
	a, err := s.accountByName(r.Context(), u)
	if errors.Is(err, pgx.ErrNoRows) {
		s.keys.burnPasswordCheck(req.Password)
		return errBadCredentials
	}
	if err != nil {
		return err
	}
	ok, rehash := s.keys.checkPassword(req.Password, a.PasswordHash)
	if !ok {
		s.logLogin(r.Context(), a.ID, false, "password", r)
		return errBadCredentials
	}
	if a.Status != "active" {
		return errBanned
	}
	if rehash {
		if h, err := s.keys.hashPassword(req.Password); err == nil {
			s.db.Exec(r.Context(), `UPDATE accounts SET password_hash=$2 WHERE id=$1`, a.ID, h)
		}
	}
	s.logLogin(r.Context(), a.ID, true, "password", r)
	resp, err := s.issue(r.Context(), a, r, true)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, resp)
}

type refreshReq struct {
	RefreshToken string `json:"refresh_token"`
}

// handleRefresh đổi refresh token (xoay vòng). Token đã thu hồi mà còn hạn bị dùng lại = có người giữ bản sao
// -> thu hồi mọi phiên của tài khoản, bắt đăng nhập lại.
func (s *server) handleRefresh(w http.ResponseWriter, r *http.Request) error {
	if err := s.limitIP(r); err != nil {
		return err
	}
	var req refreshReq
	if err := readJSON(r, &req, 1<<10); err != nil || req.RefreshToken == "" || len(req.RefreshToken) > 128 {
		return errUnauthorized
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var sid, accID int64
	var revoked *time.Time
	var expires time.Time
	err = tx.QueryRow(ctx, `SELECT id, account_id, revoked_at, expires_at FROM sessions WHERE token_hash=$1 FOR UPDATE`,
		s.keys.tokenHash(req.RefreshToken)).Scan(&sid, &accID, &revoked, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return errUnauthorized
	}
	if err != nil {
		return err
	}
	if revoked != nil {
		if time.Now().Before(expires) {
			tx.Exec(ctx, `UPDATE sessions SET revoked_at=now() WHERE account_id=$1 AND revoked_at IS NULL`, accID)
			tx.Commit(ctx)
			log.Printf("refresh token tái sử dụng — thu hồi mọi phiên tài khoản %d", accID)
		}
		return errUnauthorized
	}
	if time.Now().After(expires) {
		return errUnauthorized
	}
	if _, err := tx.Exec(ctx, `UPDATE sessions SET revoked_at=now(), last_used_at=now() WHERE id=$1`, sid); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	a, err := s.accountByID(ctx, accID)
	if err != nil {
		return errUnauthorized
	}
	if a.Status != "active" {
		return errBanned
	}
	s.logLogin(ctx, a.ID, true, "refresh", r)
	resp, err := s.issue(ctx, a, r, false)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, resp)
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) error {
	var req refreshReq
	if err := readJSON(r, &req, 1<<10); err != nil {
		return err
	}
	_, err := s.db.Exec(r.Context(), `UPDATE sessions SET revoked_at=now() WHERE token_hash=$1 AND revoked_at IS NULL`,
		s.keys.tokenHash(req.RefreshToken))
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) handleMe(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, s.view(a))
}

type identityReq struct {
	Nickname  string `json:"nickname"`
	Character string `json:"character"`
}

// handleIdentity: chọn biệt danh + nhân vật khởi đầu (một lần, ngay sau khi đăng ký).
func (s *server) handleIdentity(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	var req identityReq
	if err := readJSON(r, &req, 1<<10); err != nil {
		return err
	}
	if err := checkNickname(req.Nickname); err != nil {
		return err
	}
	if !characterRe.MatchString(req.Character) {
		return errBadCharacter
	}
	if a.Nickname != nil && *a.Nickname != "" {
		return newErr(http.StatusConflict, "identity_set", "Tài khoản đã chọn biệt danh")
	}
	a, err = scanAccount(s.db.QueryRow(r.Context(),
		`UPDATE accounts SET nickname=$2, character=$3 WHERE id=$1 RETURNING `+accountCols, a.ID, req.Nickname, req.Character))
	if isUniqueViolation(err) {
		return errNicknameTaken
	}
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, s.view(a))
}

func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}
