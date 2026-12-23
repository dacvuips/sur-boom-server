package main

// Hội (bang hội) — khớp với client scripts/social/guild_service.gd (tên lệnh, mã lỗi, hằng số, dạng dữ liệu) và
// guild_local.gd (bản mô phỏng chạy đúng luật, coi như đặc tả chạy được).
//
//	GET  /v1/guild/info                -> me
//	GET  /v1/guild/list?q=             -> {guilds: [tóm tắt]}
//	GET  /v1/guild/view?gid=           -> {guild: tóm tắt + notice, created, top}
//	POST /v1/guild/create {name, mark, intro, open}     phí guildCreateFee 💧 (trừ trong cùng giao dịch, ghi shop_ledger;
//	                                                    tài khoản GM miễn phí)
//	POST /v1/guild/join|apply {gid}    hội Tự do: vào ngay; hội Duyệt: gửi đơn (mỗi người một đơn)
//	POST /v1/guild/cancel              rút đơn
//	POST /v1/guild/approve|reject {id} hội trưởng / hội phó
//	POST /v1/guild/promote|demote|transfer|kick {id}
//	POST /v1/guild/leave|disband|upgrade · notice {text} · settings {mark?, intro?, open?} · rename {name}
// Lệnh đổi dữ liệu trả {"me": <cùng dạng info>} (+ "joined" với join/apply). Lỗi: {"code": <GuildService.ERRORS>}.
//
// me = {my_id, guild|null, role, pending {gid,name}|null, cards {cap, name}, coins}
// guild = {gid, name, mark, intro, open, notice, notice_at, created, renamed, points, tier, level, cap,
//          members[{id,name,role,contrib,joined,online}], requests[{id,name,at}] (chỉ hội trưởng / phó), chat[{id,name,text,at}]}
// Thời gian: giây unix (số thực) như bản mô phỏng. "online" luôn false: ai đang online thì máy người chơi biết từ
// danh sách sảnh của server phòng (giống bạn bè).
//
// Thẻ nâng cấp Hội / Thẻ đổi tên Hội là vật phẩm trong túi (profile.stock "guild_cap" / "guild_name", bán ở Siêu Thị
// theo catalog.json); game gửi hồ sơ lên không tăng được 2 mã này (guard.go: serverStock).
//
// Mỗi thay đổi báo người liên quan qua pg_notify (server phòng đẩy xuống máy họ): {"t":"guild","ev":...,"name","gname"}
//	ev: req (có đơn mới -> hội trưởng/phó) · join (có người vào -> cả hội) · leave (có người rời / bị đuổi -> cả hội)
//	    accepted / rejected (kết quả đơn -> người xin) · kicked (-> người bị đuổi) · disband (-> cả hội)
//	    cancel / role / notice / settings / upgrade / rename (-> cả hội hoặc hội trưởng/phó; máy chỉ tải lại, không hiện chữ)
//
// Server phòng (rooms/, khoá MATCHD_SECRET, Caddy chặn /internal/*) gọi:
//	POST /internal/guild/who    {ids}                      -> {members: [{id, gid, name, mark, role}]} (Đấu Bang Hội, rooms/gvg.go)
//	POST /internal/guild/chat   {id, text}                 -> {to: [id thành viên], msg: {"t":"gchat", id, name, text, at}}
//	POST /internal/guild/points {mid, players: [{id, pts}]} -> cộng điểm hội + đóng góp sau trận (cùng mid chỉ cộng một lần)

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const (
	roleMaster = "master"
	roleVice   = "vice"
	roleMember = "member"

	guildNameMin   = 2
	guildNameMax   = 12
	guildIntroMax  = 120
	guildNoticeMax = 200
	guildChatMax   = 80
	guildCreateFee = 5000 // 💧
	guildChatKeep  = 100  // dòng chat giữ lại mỗi hội
	guildChatShow  = 50   // dòng chat gửi kèm info
	guildListMax   = 50
	guildPtsMax    = 3 // điểm tối đa một người một trận (thắng +3)

	guildRenameAge = 30 * 24 * time.Hour // GUILD_RENAME_TOO_NEW
	guildRenameGap = 30 * 24 * time.Hour // GUILD_RENAME_COOLDOWN
	guildOldKeep   = 7 * 24 * time.Hour  // GUILD_NAME_OLD

	cardGuildCap  = "guild_cap"  // Thẻ nâng cấp Hội
	cardGuildName = "guild_name" // Thẻ đổi tên Hội

	// biểu tượng (GuildMark): 24 khung, 18 màu, 72 ký hiệu
	markFrames  = 24
	markColors  = 18
	markSymbols = 72
)

// sức chứa theo mức và điểm cần cho cấp 1..10 (GuildService.CAPS / LEVEL_PTS)
var (
	guildCaps      = []int64{30, 50, 80, 120, 200, 300, 500}
	guildLevelPts  = []int64{0, 100, 300, 700, 1500, 3000, 6000, 10000, 16000, 25000}
	guildBadWords  = []string{"dit", "địt", "lồn", "lon me", "cặc", "cac", "đéo", "deo me", "đụ", "du ma", "vcl", "vkl", "dmm", "đmm", "fuck", "shit"}
	guildReserved  = []string{"gm", "admin", "hệ thống", "he thong", "system", "server", "boom", "bomviet", "ban quản trị", "mod"}
	defaultMark    = map[string]any{"f": 1, "fc": 9, "s": 0, "sc": 15}
	errGuildBody   = errBadRequest
	errGuildNone   = newErr(http.StatusNotFound, "no_guild", "Bạn chưa ở trong hội nào")
	errInGuild     = newErr(http.StatusConflict, "in_guild", "Bạn đã ở trong một hội — rời hội trước đã")
	errGuildTaken  = newErr(http.StatusConflict, "guild_name_taken", "Tên hội này đã có người dùng")
	errGuildFull   = newErr(http.StatusConflict, "guild_full", "Hội đã đủ người")
	errNeedCard    = newErr(http.StatusConflict, "need_guild_card", "Cần 1 Thẻ nâng cấp Hội")
	errGuildMax    = newErr(http.StatusConflict, "guild_max_tier", "Hội đã ở mức tối đa")
	errGuildName   = newErr(http.StatusBadRequest, "bad_guild_name", "Tên hội 2–12 ký tự: chữ, số, dấu cách đơn")
	errNameSame    = newErr(http.StatusBadRequest, "guild_name_same", "Tên mới giống tên hội hiện tại")
	errNameBad     = newErr(http.StatusBadRequest, "guild_name_bad_word", "Tên hội có từ ngữ không phù hợp")
	errNameRes     = newErr(http.StatusBadRequest, "guild_name_reserved", "Tên hội này dành cho hệ thống")
	errNameOld     = newErr(http.StatusConflict, "guild_name_old", "Tên này vừa là tên cũ của một hội khác")
	errRenameBoss  = newErr(http.StatusForbidden, "guild_rename_master", "Chỉ hội trưởng mới đổi được tên hội")
	errRenameCard  = newErr(http.StatusConflict, "guild_rename_no_card", "Cần 1 Thẻ đổi tên Hội")
	errRenameNew   = newErr(http.StatusConflict, "guild_rename_too_new", "Hội phải thành lập đủ 30 ngày mới được đổi tên")
	errRenameCD    = newErr(http.StatusConflict, "guild_rename_cooldown", "2 lần đổi tên phải cách nhau ít nhất 30 ngày")
	errMasterLeave = newErr(http.StatusConflict, "master_leave", "Hội trưởng phải nhường chức hoặc giải tán hội trước khi rời")
	errNoPerm      = newErr(http.StatusForbidden, "no_permission", "Bạn không có quyền làm việc này")
	errGuildCoins  = newErr(http.StatusConflict, "not_enough_coins", "Không đủ 💧")
	errGuildNF     = newErr(http.StatusNotFound, "not_found", "Không tìm thấy hội")
	errNotMember   = newErr(http.StatusNotFound, "not_member", "Người này không ở trong hội của bạn")
	errGuildReq    = newErr(http.StatusNotFound, "no_request", "Đơn này không còn nữa")
	errApplied     = newErr(http.StatusConflict, "applied", "Bạn đang có đơn xin vào một hội — huỷ đơn đó trước đã")
	errTooLong     = newErr(http.StatusBadRequest, "too_long", "Nội dung dài quá")
	errEmpty       = newErr(http.StatusBadRequest, "empty", "Chưa viết nội dung")
)

func guildCap(tier int64) int64 {
	if tier < 1 {
		tier = 1
	}
	if tier > int64(len(guildCaps)) {
		tier = int64(len(guildCaps))
	}
	return guildCaps[tier-1]
}

func guildLevel(points int64) int {
	lv := 1
	for i, p := range guildLevelPts {
		if points >= p {
			lv = i + 1
		}
	}
	return lv
}

// checkGuildName: luật tên hội giống GuildService.check_name (máy kiểm trước, server kiểm lại).
func checkGuildName(name string) error {
	s := strings.TrimSpace(name)
	n := utf8.RuneCountInString(s)
	if n < guildNameMin || n > guildNameMax || s != name || strings.Contains(s, "  ") {
		return errGuildName
	}
	for _, r := range s {
		if !(r == ' ' || (r >= '0' && r <= '9') || unicode.ToUpper(r) != unicode.ToLower(r)) {
			return errGuildName
		}
	}
	low := strings.ToLower(s)
	for _, w := range guildBadWords {
		if strings.Contains(low, w) {
			return errNameBad
		}
	}
	for _, w := range guildReserved {
		if low == w || strings.HasPrefix(low, w+" ") {
			return errNameRes
		}
	}
	return nil
}

// guildNameError: luật chung + trùng hội khác + tên cũ còn bị giữ. skip: hội đang đổi tên (bỏ qua chính nó).
func guildNameError(ctx context.Context, tx pgx.Tx, name string, skip int64) error {
	if err := checkGuildName(name); err != nil {
		return err
	}
	var x int
	err := tx.QueryRow(ctx, `SELECT 1 FROM guilds WHERE name_key = $1 AND gid <> $2`, strings.ToLower(name), skip).Scan(&x)
	if err == nil {
		return errGuildTaken
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	err = tx.QueryRow(ctx, `SELECT 1 FROM guild_old_names WHERE name = $1 AND until > now()`, strings.ToLower(name)).Scan(&x)
	if err == nil {
		return errNameOld
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}

func keepOldName(ctx context.Context, tx pgx.Tx, name string) error {
	_, err := tx.Exec(ctx, `INSERT INTO guild_old_names(name, until) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET until = EXCLUDED.until`, strings.ToLower(name), time.Now().Add(guildOldKeep))
	return err
}

// cleanMark: biểu tượng {f, fc, s, sc} về đúng khoảng (posmod như GuildLocal._clean_mark).
func cleanMark(m map[string]any) []byte {
	get := func(k string, def, mod int) int {
		v, ok := num(m[k])
		if !ok {
			v = float64(def)
		}
		i := int(v) % mod
		if i < 0 {
			i += mod
		}
		return i
	}
	b, _ := json.Marshal(map[string]int{"f": get("f", 0, markFrames), "fc": get("fc", 0, markColors),
		"s": get("s", 0, markSymbols), "sc": get("sc", 15, markColors)})
	return b
}

// cleanGuildText: bỏ khoảng trắng đầu / cuối và ký tự điều khiển (giữ xuống dòng nếu keepNL).
func cleanGuildText(s string, keepNL bool) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' && keepNL {
			return r
		}
		if unicode.IsControl(r) || r == utf8.RuneError {
			return ' '
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

func unixF(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func unixP(t *time.Time) float64 {
	if t == nil {
		return 0
	}
	return unixF(*t)
}

// ---------------------------------------------------------------- đọc dữ liệu

type guildRow struct {
	GID       int64
	Name      string
	Mark      json.RawMessage
	Intro     string
	Open      bool
	Notice    string
	NoticeAt  *time.Time
	CreatedAt time.Time
	RenamedAt *time.Time
	Points    int64
	Tier      int64
}

const guildCols = `gid, name, mark, intro, open, notice, notice_at, created_at, renamed_at, points, tier`

func scanGuild(row pgx.Row) (guildRow, error) {
	var g guildRow
	err := row.Scan(&g.GID, &g.Name, &g.Mark, &g.Intro, &g.Open, &g.Notice, &g.NoticeAt, &g.CreatedAt, &g.RenamedAt, &g.Points, &g.Tier)
	return g, err
}

// lockGuild khoá (FOR UPDATE) dòng hội: mọi thay đổi thành viên / đơn của một hội đi lần lượt qua khoá này.
func lockGuild(ctx context.Context, tx pgx.Tx, gid int64) (guildRow, error) {
	g, err := scanGuild(tx.QueryRow(ctx, `SELECT `+guildCols+` FROM guilds WHERE gid = $1 FOR UPDATE`, gid))
	if errors.Is(err, pgx.ErrNoRows) {
		return g, errGuildNF
	}
	return g, err
}

// myGuild: hội của mình (đã khoá dòng hội) + chức. Không ở hội nào: gid 0.
func myGuild(ctx context.Context, tx pgx.Tx, id int64) (guildRow, string, error) {
	var gid int64
	err := tx.QueryRow(ctx, `SELECT gid FROM guild_members WHERE account_id = $1`, id).Scan(&gid)
	if errors.Is(err, pgx.ErrNoRows) {
		return guildRow{}, "", nil
	}
	if err != nil {
		return guildRow{}, "", err
	}
	g, err := lockGuild(ctx, tx, gid)
	if errors.Is(err, errGuildNF) {
		return guildRow{}, "", nil
	}
	if err != nil {
		return guildRow{}, "", err
	}
	var role string // đọc lại sau khi khoá: trong lúc chờ khoá có thể đã bị đuổi
	err = tx.QueryRow(ctx, `SELECT role FROM guild_members WHERE account_id = $1 AND gid = $2`, id, gid).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return guildRow{}, "", nil
	}
	return g, role, err
}

func countMembers(ctx context.Context, tx pgx.Tx, gid int64) (int64, error) {
	return countRow(ctx, tx, `SELECT count(*) FROM guild_members WHERE gid = $1`, gid)
}

func roleOf(ctx context.Context, tx pgx.Tx, gid, id int64) (string, error) {
	var role string
	err := tx.QueryRow(ctx, `SELECT role FROM guild_members WHERE account_id = $1 AND gid = $2`, id, gid).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return role, err
}

func nameByID(ctx context.Context, tx pgx.Tx, id int64) (string, error) {
	var n string
	err := tx.QueryRow(ctx, `SELECT `+friendNameExpr+` FROM accounts a WHERE a.id = $1`, id).Scan(&n)
	return n, err
}

// memberIDs: id thành viên của hội (roles rỗng = mọi chức), bỏ qua `except`.
func memberIDs(ctx context.Context, tx pgx.Tx, gid int64, except int64, roles ...string) ([]int64, error) {
	if len(roles) == 0 {
		roles = []string{roleMaster, roleVice, roleMember}
	}
	rows, err := tx.Query(ctx, `SELECT account_id FROM guild_members WHERE gid = $1 AND role = ANY($2) AND account_id <> $3`,
		gid, roles, except)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// notifyMany: một tin realtime cho nhiều người (server phòng: payload {"to": -1, "tos": [...]}).
// to = -1 để server phòng bản cũ (chưa biết "tos") bỏ qua tin thay vì phát cho mọi người đang mở Chợ.
func notifyMany(ctx context.Context, tx pgx.Tx, ids []int64, msg map[string]any) error {
	for len(ids) > 0 {
		n := min(len(ids), 400) // giữ payload dưới giới hạn ~8000 byte của NOTIFY
		b, err := json.Marshal(map[string]any{"to": -1, "tos": ids[:n], "msg": msg})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, notifyChannel, string(b)); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

func guildMsg(ev string, kv ...any) map[string]any {
	m := map[string]any{"t": "guild", "ev": ev}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m
}

// notifyGuild: báo cả hội (trừ except), hoặc chỉ các chức trong roles.
func notifyGuild(ctx context.Context, tx pgx.Tx, gid, except int64, msg map[string]any, roles ...string) error {
	ids, err := memberIDs(ctx, tx, gid, except, roles...)
	if err != nil {
		return err
	}
	return notifyMany(ctx, tx, ids, msg)
}

// readProfile: hồ sơ không khoá (đọc 💧 + thẻ hội cho "me").
func readProfile(ctx context.Context, tx pgx.Tx, id int64) (*gameProfile, error) {
	p := &gameProfile{accountID: id, data: map[string]any{}}
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT rev, data FROM profiles WHERE account_id = $1`, id).Scan(&p.rev, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &p.data); err != nil || p.data == nil {
		p.data = map[string]any{}
	}
	return p, nil
}

type guildMember struct {
	ID      int64   `json:"id"`
	Name    string  `json:"name"`
	Role    string  `json:"role"`
	Contrib int64   `json:"contrib"`
	Joined  float64 `json:"joined"`
	Online  bool    `json:"online"`
}

type guildLine struct {
	ID   int64   `json:"id"`
	Name string  `json:"name"`
	Text string  `json:"text"`
	At   float64 `json:"at"`
}

type guildReqRow struct {
	ID   int64   `json:"id"`
	Name string  `json:"name"`
	At   float64 `json:"at"`
}

func guildMembers(ctx context.Context, tx pgx.Tx, gid int64) ([]guildMember, error) {
	rows, err := tx.Query(ctx, `SELECT m.account_id, `+friendNameExpr+`, m.role, m.contrib, m.joined_at
		FROM guild_members m JOIN accounts a ON a.id = m.account_id WHERE m.gid = $1
		ORDER BY CASE m.role WHEN 'master' THEN 0 WHEN 'vice' THEN 1 ELSE 2 END, m.contrib DESC, m.joined_at`, gid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []guildMember{}
	for rows.Next() {
		var m guildMember
		var at time.Time
		if err := rows.Scan(&m.ID, &m.Name, &m.Role, &m.Contrib, &at); err != nil {
			return nil, err
		}
		m.Joined = unixF(at)
		out = append(out, m)
	}
	return out, rows.Err()
}

// guildFull: dữ liệu hội đầy đủ cho "me". Đơn xin chỉ hội trưởng / hội phó thấy.
func guildFull(ctx context.Context, tx pgx.Tx, g guildRow, role string) (map[string]any, error) {
	members, err := guildMembers(ctx, tx, g.GID)
	if err != nil {
		return nil, err
	}
	reqs := []guildReqRow{}
	if role == roleMaster || role == roleVice {
		rows, err := tx.Query(ctx, `SELECT r.account_id, `+friendNameExpr+`, r.created_at
			FROM guild_requests r JOIN accounts a ON a.id = r.account_id WHERE r.gid = $1 ORDER BY r.created_at`, g.GID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var q guildReqRow
			var at time.Time
			if err := rows.Scan(&q.ID, &q.Name, &at); err != nil {
				rows.Close()
				return nil, err
			}
			q.At = unixF(at)
			reqs = append(reqs, q)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	chat := []guildLine{}
	rows, err := tx.Query(ctx, `SELECT account_id, name, text, at FROM
		(SELECT id, account_id, name, text, at FROM guild_chat WHERE gid = $1 ORDER BY id DESC LIMIT $2) c ORDER BY id`,
		g.GID, guildChatShow)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c guildLine
		var at time.Time
		if err := rows.Scan(&c.ID, &c.Name, &c.Text, &at); err != nil {
			rows.Close()
			return nil, err
		}
		c.At = unixF(at)
		chat = append(chat, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"gid": g.GID, "name": g.Name, "mark": g.Mark, "intro": g.Intro, "open": g.Open,
		"notice": g.Notice, "notice_at": unixP(g.NoticeAt), "created": unixF(g.CreatedAt), "renamed": unixP(g.RenamedAt),
		"points": g.Points, "tier": g.Tier, "level": guildLevel(g.Points), "cap": guildCap(g.Tier),
		"members": members, "requests": reqs, "chat": chat}, nil
}

// guildMe: trạng thái hội của mình (lệnh "info"; mọi lệnh đổi dữ liệu trả kèm).
func guildMe(ctx context.Context, tx pgx.Tx, id int64) (map[string]any, error) {
	p, err := readProfile(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	me := map[string]any{"my_id": id, "guild": nil, "role": "", "pending": nil,
		"cards": map[string]any{"cap": p.stock(cardGuildCap), "name": p.stock(cardGuildName)}, "coins": p.num("coins")}
	var gid int64
	var role string
	err = tx.QueryRow(ctx, `SELECT gid, role FROM guild_members WHERE account_id = $1`, id).Scan(&gid, &role)
	if err == nil {
		g, err := scanGuild(tx.QueryRow(ctx, `SELECT `+guildCols+` FROM guilds WHERE gid = $1`, gid))
		if err != nil {
			return nil, err
		}
		full, err := guildFull(ctx, tx, g, role)
		if err != nil {
			return nil, err
		}
		me["guild"], me["role"] = full, role
		return me, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var pg int64
	var pname string
	err = tx.QueryRow(ctx, `SELECT r.gid, g.name FROM guild_requests r JOIN guilds g ON g.gid = r.gid
		WHERE r.account_id = $1`, id).Scan(&pg, &pname)
	if err == nil {
		me["pending"] = map[string]any{"gid": pg, "name": pname}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return me, nil
}

// ---------------------------------------------------------------- GET

func (s *server) handleGuildInfo(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	var me map[string]any
	err = s.inTx(r.Context(), func(tx pgx.Tx) error {
		var e error
		me, e = guildMe(r.Context(), tx, a.ID)
		return e
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, me)
}

const guildSummarySQL = `SELECT g.gid, g.name, g.mark, g.intro, g.open, g.points, g.tier,
	(SELECT count(*) FROM guild_members m WHERE m.gid = g.gid),
	COALESCE((SELECT ` + friendNameExpr + ` FROM guild_members m JOIN accounts a ON a.id = m.account_id
		WHERE m.gid = g.gid AND m.role = 'master'), '')
	FROM guilds g `

func scanSummary(row pgx.Row, mine, pending int64) (map[string]any, error) {
	var gid, points, tier, n int64
	var name, intro, master string
	var mark json.RawMessage
	var open bool
	if err := row.Scan(&gid, &name, &mark, &intro, &open, &points, &tier, &n, &master); err != nil {
		return nil, err
	}
	return map[string]any{"gid": gid, "name": name, "mark": mark, "intro": intro, "open": open, "members": n,
		"cap": guildCap(tier), "points": points, "level": guildLevel(points), "master": master,
		"applied": pending == gid, "mine": mine == gid}, nil
}

// mineAndPending: hội của mình và hội mình đang xin vào (0 = không có).
func mineAndPending(ctx context.Context, tx pgx.Tx, id int64) (int64, int64) {
	var mine, pending int64
	tx.QueryRow(ctx, `SELECT gid FROM guild_members WHERE account_id = $1`, id).Scan(&mine)
	tx.QueryRow(ctx, `SELECT gid FROM guild_requests WHERE account_id = $1`, id).Scan(&pending)
	return mine, pending
}

func (s *server) handleGuildList(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	q := strings.ToLower(truncRunes(strings.TrimSpace(r.URL.Query().Get("q")), 40))
	ctx := r.Context()
	out := []map[string]any{}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		out = out[:0]
		mine, pending := mineAndPending(ctx, tx, a.ID)
		rows, err := tx.Query(ctx, guildSummarySQL+`WHERE $1 = '' OR strpos(g.name_key, $1) > 0
			ORDER BY g.points DESC, g.gid LIMIT $2`, q, guildListMax)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			m, err := scanSummary(rows, mine, pending)
			if err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"guilds": out})
}

func (s *server) handleGuildView(w http.ResponseWriter, r *http.Request) error {
	a, err := s.requireAccount(r)
	if err != nil {
		return err
	}
	gid, _ := strconv.ParseInt(r.URL.Query().Get("gid"), 10, 64)
	ctx := r.Context()
	var out map[string]any
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		mine, pending := mineAndPending(ctx, tx, a.ID)
		m, err := scanSummary(tx.QueryRow(ctx, guildSummarySQL+`WHERE g.gid = $1`, gid), mine, pending)
		if errors.Is(err, pgx.ErrNoRows) {
			return errGuildNF
		}
		if err != nil {
			return err
		}
		g, err := scanGuild(tx.QueryRow(ctx, `SELECT `+guildCols+` FROM guilds WHERE gid = $1`, gid))
		if err != nil {
			return err
		}
		m["notice"], m["created"] = g.Notice, unixF(g.CreatedAt)
		members, err := guildMembers(ctx, tx, gid)
		if err != nil {
			return err
		}
		// 5 người đóng góp nhiều nhất
		top := []map[string]any{}
		for len(top) < 5 && len(members) > 0 {
			bi := 0
			for i, x := range members {
				if x.Contrib > members[bi].Contrib {
					bi = i
				}
			}
			x := members[bi]
			top = append(top, map[string]any{"name": x.Name, "role": x.Role, "contrib": x.Contrib})
			members = append(members[:bi], members[bi+1:]...)
		}
		m["top"] = top
		out = m
		return nil
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"guild": out})
}

// ---------------------------------------------------------------- POST

// guildReq: thân lệnh POST (mỗi lệnh dùng vài trường). Không gửi thân (lệnh không cần dữ liệu) cũng được.
type guildReq struct {
	GID   int64          `json:"gid"`
	ID    int64          `json:"id"`
	Name  *string        `json:"name"`
	Text  *string        `json:"text"`
	Intro *string        `json:"intro"`
	Open  *bool          `json:"open"`
	Mark  map[string]any `json:"mark"`
}

func readGuildReq(r *http.Request) (guildReq, error) {
	var req guildReq
	b, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
	if err != nil {
		return req, errGuildBody
	}
	if strings.TrimSpace(string(b)) == "" {
		return req, nil
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, errGuildBody
	}
	return req, nil
}

func strOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// guildAct: chung cho mọi lệnh POST — xác thực, giới hạn tần suất, chạy fn trong một giao dịch rồi trả {me, ...}.
type guildActFn func(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, role string, req guildReq) (map[string]any, error)

func (s *server) guildAct(fn guildActFn, needGuild bool) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		a, err := s.economyAccount(r)
		if err != nil {
			return err
		}
		req, err := readGuildReq(r)
		if err != nil {
			return err
		}
		ctx := r.Context()
		var out map[string]any
		err = s.inTx(ctx, func(tx pgx.Tx) error {
			g, role, err := myGuild(ctx, tx, a.ID)
			if err != nil {
				return err
			}
			if needGuild && g.GID == 0 {
				return errGuildNone
			}
			extra, err := fn(ctx, tx, a, g, role, req)
			if err != nil {
				return err
			}
			me, err := guildMe(ctx, tx, a.ID)
			if err != nil {
				return err
			}
			out = map[string]any{"me": me}
			for k, v := range extra {
				out[k] = v
			}
			return nil
		})
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, out)
	}
}

func hasRequest(ctx context.Context, tx pgx.Tx, id int64) (bool, error) {
	var x int
	err := tx.QueryRow(ctx, `SELECT 1 FROM guild_requests WHERE account_id = $1`, id).Scan(&x)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// guildCreateAct: bọc guildCreate để biết người lập hội có phải GM không (GM lập hội miễn phí, như mua
// miễn phí trong Siêu Thị — xem account/shop.go).
func (s *server) guildCreateAct() guildActFn {
	return func(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, role string, req guildReq) (map[string]any, error) {
		return guildCreate(ctx, tx, a, g, role, req, s.isGM(a))
	}
}

func guildCreate(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, _ string, req guildReq, gm bool) (map[string]any, error) {
	if g.GID != 0 {
		return nil, errInGuild
	}
	if pend, err := hasRequest(ctx, tx, a.ID); err != nil || pend {
		if err != nil {
			return nil, err
		}
		return nil, errApplied
	}
	name := strOr(req.Name)
	if err := guildNameError(ctx, tx, name, 0); err != nil {
		return nil, err
	}
	p, err := lockProfile(ctx, tx, a.ID)
	if err != nil {
		return nil, err
	}
	fee := int64(guildCreateFee)
	if gm {
		fee = 0 // GM lập hội không mất 💧
	}
	if p.num("coins") < fee {
		return nil, errGuildCoins
	}
	if fee > 0 {
		p.setNum("coins", p.num("coins")-fee)
		if err := p.save(ctx, tx); err != nil {
			return nil, err
		}
		if err := writeLedger(ctx, tx, a.ID, ledgerRow{Kind: "guild_create", Item: name, Qty: 1, DCoins: -fee}); err != nil {
			return nil, err
		}
	}
	open := req.Open == nil || *req.Open
	mark := cleanMark(req.Mark)
	if req.Mark == nil {
		mark, _ = json.Marshal(defaultMark)
	}
	intro := truncRunes(cleanGuildText(strOr(req.Intro), false), guildIntroMax)
	var gid int64
	err = tx.QueryRow(ctx, `INSERT INTO guilds(name, name_key, mark, intro, open) VALUES ($1, $2, $3, $4, $5) RETURNING gid`,
		name, strings.ToLower(name), mark, intro, open).Scan(&gid)
	if isUniqueViolation(err) {
		return nil, errGuildTaken
	}
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO guild_members(account_id, gid, role) VALUES ($1, $2, 'master')`, a.ID, gid)
	if isUniqueViolation(err) {
		return nil, errInGuild
	}
	if err != nil {
		return nil, err
	}
	return nil, notify(ctx, tx, a.ID, p.walletMsg())
}

// guildJoin: "join" và "apply" như bản mô phỏng — hội Tự do vào ngay, hội Duyệt thì gửi đơn.
func guildJoin(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, _ string, req guildReq) (map[string]any, error) {
	if g.GID != 0 {
		return nil, errInGuild
	}
	if pend, err := hasRequest(ctx, tx, a.ID); err != nil || pend {
		if err != nil {
			return nil, err
		}
		return nil, errApplied
	}
	tg, err := lockGuild(ctx, tx, req.GID)
	if err != nil {
		return nil, err
	}
	n, err := countMembers(ctx, tx, tg.GID)
	if err != nil {
		return nil, err
	}
	if n >= guildCap(tg.Tier) {
		return nil, errGuildFull
	}
	me := displayName(a)
	if tg.Open {
		_, err := tx.Exec(ctx, `INSERT INTO guild_members(account_id, gid, role) VALUES ($1, $2, 'member')`, a.ID, tg.GID)
		if isUniqueViolation(err) {
			return nil, errInGuild
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"joined": true}, notifyGuild(ctx, tx, tg.GID, a.ID, guildMsg("join", "name", me, "gname", tg.Name))
	}
	_, err = tx.Exec(ctx, `INSERT INTO guild_requests(account_id, gid) VALUES ($1, $2)`, a.ID, tg.GID)
	if isUniqueViolation(err) {
		return nil, errApplied
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"joined": false},
		notifyGuild(ctx, tx, tg.GID, a.ID, guildMsg("req", "name", me, "gname", tg.Name), roleMaster, roleVice)
}

func guildCancel(ctx context.Context, tx pgx.Tx, a accountRow, _ guildRow, _ string, _ guildReq) (map[string]any, error) {
	var gid int64
	err := tx.QueryRow(ctx, `DELETE FROM guild_requests WHERE account_id = $1 RETURNING gid`, a.ID).Scan(&gid)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // không có đơn: coi như đã huỷ (như bản mô phỏng)
	}
	if err != nil {
		return nil, err
	}
	return nil, notifyGuild(ctx, tx, gid, a.ID, guildMsg("cancel", "name", displayName(a)), roleMaster, roleVice)
}

func staff(role string) bool { return role == roleMaster || role == roleVice }

func guildAnswer(approve bool) guildActFn {
	return func(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, role string, req guildReq) (map[string]any, error) {
		if !staff(role) {
			return nil, errNoPerm
		}
		var x int
		err := tx.QueryRow(ctx, `DELETE FROM guild_requests WHERE account_id = $1 AND gid = $2 RETURNING 1`, req.ID, g.GID).Scan(&x)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errGuildReq
		}
		if err != nil {
			return nil, err
		}
		if !approve {
			return nil, notify(ctx, tx, req.ID, guildMsg("rejected", "gname", g.Name))
		}
		n, err := countMembers(ctx, tx, g.GID)
		if err != nil {
			return nil, err
		}
		if n >= guildCap(g.Tier) {
			return nil, errGuildFull
		}
		_, err = tx.Exec(ctx, `INSERT INTO guild_members(account_id, gid, role) VALUES ($1, $2, 'member')`, req.ID, g.GID)
		if isUniqueViolation(err) {
			return nil, errGuildReq // (không xảy ra: người có đơn không vào được hội khác)
		}
		if err != nil {
			return nil, err
		}
		who, err := nameByID(ctx, tx, req.ID)
		if err != nil {
			return nil, err
		}
		if err := notify(ctx, tx, req.ID, guildMsg("accepted", "gname", g.Name)); err != nil {
			return nil, err
		}
		ids, err := memberIDs(ctx, tx, g.GID, a.ID)
		if err != nil {
			return nil, err
		}
		others := ids[:0]
		for _, id := range ids {
			if id != req.ID {
				others = append(others, id)
			}
		}
		return nil, notifyMany(ctx, tx, others, guildMsg("join", "name", who, "gname", g.Name))
	}
}

// guildMemberCmd: promote / demote / transfer / kick.
func guildMemberCmd(cmd string) guildActFn {
	return func(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, role string, req guildReq) (map[string]any, error) {
		if req.ID == a.ID {
			return nil, errNotMember
		}
		trole, err := roleOf(ctx, tx, g.GID, req.ID)
		if err != nil {
			return nil, err
		}
		if trole == "" {
			return nil, errNotMember
		}
		boss := role == roleMaster
		who, err := nameByID(ctx, tx, req.ID)
		if err != nil {
			return nil, err
		}
		set := func(id int64, r string) error {
			_, err := tx.Exec(ctx, `UPDATE guild_members SET role = $2 WHERE account_id = $1`, id, r)
			return err
		}
		switch cmd {
		case "promote":
			if !boss || trole != roleMember {
				return nil, errNoPerm
			}
			err = set(req.ID, roleVice)
		case "demote":
			if !boss || trole != roleVice {
				return nil, errNoPerm
			}
			err = set(req.ID, roleMember)
		case "transfer":
			if !boss {
				return nil, errNoPerm
			}
			if err = set(a.ID, roleVice); err == nil { // hạ mình trước: mỗi hội chỉ một hội trưởng (chỉ mục duy nhất)
				err = set(req.ID, roleMaster)
			}
		case "kick": // hội trưởng đuổi được mọi người; hội phó chỉ đuổi thành viên thường
			if !(boss || (staff(role) && trole == roleMember)) {
				return nil, errNoPerm
			}
			if _, err = tx.Exec(ctx, `DELETE FROM guild_members WHERE account_id = $1`, req.ID); err != nil {
				return nil, err
			}
			if err := notify(ctx, tx, req.ID, guildMsg("kicked", "gname", g.Name)); err != nil {
				return nil, err
			}
			return nil, notifyGuild(ctx, tx, g.GID, a.ID, guildMsg("leave", "name", who, "gname", g.Name))
		}
		if err != nil {
			return nil, err
		}
		return nil, notifyGuild(ctx, tx, g.GID, a.ID, guildMsg("role", "name", who, "gname", g.Name))
	}
}

func guildLeave(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, role string, _ guildReq) (map[string]any, error) {
	if role == roleMaster {
		return nil, errMasterLeave
	}
	if _, err := tx.Exec(ctx, `DELETE FROM guild_members WHERE account_id = $1`, a.ID); err != nil {
		return nil, err
	}
	return nil, notifyGuild(ctx, tx, g.GID, a.ID, guildMsg("leave", "name", displayName(a), "gname", g.Name))
}

func guildDisband(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, role string, _ guildReq) (map[string]any, error) {
	if role != roleMaster {
		return nil, errNoPerm
	}
	ids, err := memberIDs(ctx, tx, g.GID, a.ID)
	if err != nil {
		return nil, err
	}
	var applicants []int64
	rows, err := tx.Query(ctx, `SELECT account_id FROM guild_requests WHERE gid = $1`, g.GID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		applicants = append(applicants, id)
	}
	rows.Close()
	if err := keepOldName(ctx, tx, g.Name); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM guilds WHERE gid = $1`, g.GID); err != nil { // thành viên, đơn, chat xoá theo
		return nil, err
	}
	if err := notifyMany(ctx, tx, ids, guildMsg("disband", "gname", g.Name)); err != nil {
		return nil, err
	}
	return nil, notifyMany(ctx, tx, applicants, guildMsg("rejected", "gname", g.Name))
}

func guildNotice(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, role string, req guildReq) (map[string]any, error) {
	if !staff(role) {
		return nil, errNoPerm
	}
	text := cleanGuildText(strOr(req.Text), true)
	if utf8.RuneCountInString(text) > guildNoticeMax {
		return nil, errTooLong
	}
	if _, err := tx.Exec(ctx, `UPDATE guilds SET notice = $2, notice_at = now() WHERE gid = $1`, g.GID, text); err != nil {
		return nil, err
	}
	return nil, notifyGuild(ctx, tx, g.GID, a.ID, guildMsg("notice", "gname", g.Name))
}

func guildSettings(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, role string, req guildReq) (map[string]any, error) {
	if role != roleMaster {
		return nil, errNoPerm
	}
	mark := []byte(g.Mark)
	if req.Mark != nil {
		mark = cleanMark(req.Mark)
	}
	intro := g.Intro
	if req.Intro != nil {
		intro = truncRunes(cleanGuildText(*req.Intro, false), guildIntroMax)
	}
	open := g.Open
	if req.Open != nil {
		open = *req.Open
	}
	if _, err := tx.Exec(ctx, `UPDATE guilds SET mark = $2, intro = $3, open = $4 WHERE gid = $1`, g.GID, mark, intro, open); err != nil {
		return nil, err
	}
	return nil, notifyGuild(ctx, tx, g.GID, a.ID, guildMsg("settings", "gname", g.Name))
}

// useCard: bớt 1 thẻ hội trong túi (hồ sơ khoá trong cùng giao dịch), ghi nhật ký, báo máy tải lại hồ sơ.
func useCard(ctx context.Context, tx pgx.Tx, id int64, card, kind string, none *apiError) error {
	p, err := lockProfile(ctx, tx, id)
	if err != nil {
		return err
	}
	if p.stock(card) <= 0 {
		return none
	}
	p.addStock(card, -1)
	if err := p.save(ctx, tx); err != nil {
		return err
	}
	if err := writeLedger(ctx, tx, id, ledgerRow{Kind: kind, Item: card, Qty: 1}); err != nil {
		return err
	}
	return notify(ctx, tx, id, p.walletMsg())
}

func guildUpgrade(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, role string, _ guildReq) (map[string]any, error) {
	if role != roleMaster {
		return nil, errNoPerm
	}
	if g.Tier >= int64(len(guildCaps)) {
		return nil, errGuildMax
	}
	if err := useCard(ctx, tx, a.ID, cardGuildCap, "guild_upgrade", errNeedCard); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE guilds SET tier = tier + 1 WHERE gid = $1`, g.GID); err != nil {
		return nil, err
	}
	return nil, notifyGuild(ctx, tx, g.GID, a.ID, guildMsg("upgrade", "gname", g.Name))
}

func guildRename(ctx context.Context, tx pgx.Tx, a accountRow, g guildRow, role string, req guildReq) (map[string]any, error) {
	if role != roleMaster {
		return nil, errRenameBoss
	}
	p, err := readProfile(ctx, tx, a.ID)
	if err != nil {
		return nil, err
	}
	if p.stock(cardGuildName) <= 0 {
		return nil, errRenameCard
	}
	name := strOr(req.Name)
	if name == g.Name {
		return nil, errNameSame
	}
	if err := guildNameError(ctx, tx, name, g.GID); err != nil {
		return nil, err
	}
	now := time.Now()
	if now.Sub(g.CreatedAt) < guildRenameAge {
		return nil, errRenameNew
	}
	if g.RenamedAt != nil && now.Sub(*g.RenamedAt) < guildRenameGap {
		return nil, errRenameCD
	}
	if err := keepOldName(ctx, tx, g.Name); err != nil {
		return nil, err
	}
	if err := useCard(ctx, tx, a.ID, cardGuildName, "guild_rename", errRenameCard); err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE guilds SET name = $2, name_key = $3, renamed_at = now() WHERE gid = $1`,
		g.GID, name, strings.ToLower(name))
	if isUniqueViolation(err) {
		return nil, errGuildTaken
	}
	if err != nil {
		return nil, err
	}
	return nil, notifyGuild(ctx, tx, g.GID, a.ID, guildMsg("rename", "gname", name))
}

// ---------------------------------------------------------------- nội bộ (server phòng)

func (s *server) internalOK(r *http.Request) error {
	sec := s.cfg.InternalSecret
	if sec == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Internal-Secret")), []byte(sec)) != 1 {
		return errForbidden
	}
	return nil
}

// guildChat lưu một dòng chat hội, trả dòng chat + id mọi thành viên (server phòng phát cho ai đang online).
func (s *server) guildChat(ctx context.Context, id int64, text string) (map[string]any, []int64, error) {
	text = cleanGuildText(text, false)
	if text == "" {
		return nil, nil, errEmpty
	}
	if utf8.RuneCountInString(text) > guildChatMax {
		return nil, nil, errTooLong
	}
	var msg map[string]any
	var to []int64
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var gid int64
		err := tx.QueryRow(ctx, `SELECT gid FROM guild_members WHERE account_id = $1`, id).Scan(&gid)
		if errors.Is(err, pgx.ErrNoRows) {
			return errGuildNone
		}
		if err != nil {
			return err
		}
		name, err := nameByID(ctx, tx, id)
		if err != nil {
			return err
		}
		var at time.Time
		if err := tx.QueryRow(ctx, `INSERT INTO guild_chat(gid, account_id, name, text) VALUES ($1, $2, $3, $4) RETURNING at`,
			gid, id, name, text).Scan(&at); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM guild_chat WHERE gid = $1 AND id <= (
			SELECT id FROM guild_chat WHERE gid = $1 ORDER BY id DESC OFFSET $2 LIMIT 1)`, gid, guildChatKeep); err != nil {
			return err
		}
		if to, err = memberIDs(ctx, tx, gid, 0); err != nil {
			return err
		}
		msg = map[string]any{"t": "gchat", "id": id, "name": name, "text": text, "at": unixF(at)}
		return nil
	})
	return msg, to, err
}

func (s *server) handleInternalGuildChat(w http.ResponseWriter, r *http.Request) error {
	if err := s.internalOK(r); err != nil {
		return err
	}
	var req struct {
		ID   int64  `json:"id"`
		Text string `json:"text"`
	}
	if err := readJSON(r, &req, 2<<10); err != nil {
		return err
	}
	msg, to, err := s.guildChat(r.Context(), req.ID, req.Text)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"to": to, "msg": msg})
}

type guildPts struct {
	ID  int64 `json:"id"`
	Pts int64 `json:"pts"`
}

// guildPoints cộng điểm hội + đóng góp sau trận. Cùng mid chỉ cộng một lần (server phòng gọi lại được).
func (s *server) guildPoints(ctx context.Context, mid string, players []guildPts) error {
	if len(mid) < 3 || len(mid) > 96 || len(players) > 16 {
		return errBadRequest
	}
	ids := make([]int64, 0, len(players))
	pts := make([]int64, 0, len(players))
	for _, p := range players {
		if p.ID > 0 && p.Pts > 0 {
			ids = append(ids, p.ID)
			pts = append(pts, min(p.Pts, guildPtsMax))
		}
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var fresh bool
		err := tx.QueryRow(ctx, `INSERT INTO guild_points_log(mid) VALUES ($1) ON CONFLICT DO NOTHING RETURNING true`, mid).Scan(&fresh)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // đã cộng rồi
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM guild_points_log WHERE created_at < now() - interval '7 days'`); err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		_, err = tx.Exec(ctx, `WITH v AS (SELECT * FROM unnest($1::bigint[], $2::bigint[]) AS t(id, pts)),
			m AS (UPDATE guild_members gm SET contrib = gm.contrib + v.pts FROM v WHERE gm.account_id = v.id
				RETURNING gm.gid, v.pts)
			UPDATE guilds g SET points = g.points + s.p FROM (SELECT gid, sum(pts) AS p FROM m GROUP BY gid) s
			WHERE g.gid = s.gid`, ids, pts)
		return err
	})
}

func (s *server) handleInternalGuildPoints(w http.ResponseWriter, r *http.Request) error {
	if err := s.internalOK(r); err != nil {
		return err
	}
	var req struct {
		Mid     string     `json:"mid"`
		Players []guildPts `json:"players"`
	}
	if err := readJSON(r, &req, 4<<10); err != nil {
		return err
	}
	if err := s.guildPoints(r.Context(), req.Mid, req.Players); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// guildWhoIs: hội + chức của các tài khoản (server phòng kiểm quyền Đấu Bang Hội, rooms/gvg.go). Người không có hội bị bỏ qua.
func (s *server) guildWhoIs(ctx context.Context, ids []int64) ([]map[string]any, error) {
	rows, err := s.db.Query(ctx, `SELECT m.account_id, g.gid, g.name, g.mark, m.role
		FROM guild_members m JOIN guilds g ON g.gid = m.gid WHERE m.account_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, gid int64
		var name, role string
		var mark json.RawMessage
		if err := rows.Scan(&id, &gid, &name, &mark, &role); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"id": id, "gid": gid, "name": name, "mark": mark, "role": role})
	}
	return out, rows.Err()
}

func (s *server) handleInternalGuildWho(w http.ResponseWriter, r *http.Request) error {
	if err := s.internalOK(r); err != nil {
		return err
	}
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if err := readJSON(r, &req, 16<<10); err != nil {
		return err
	}
	if len(req.IDs) == 0 || len(req.IDs) > 500 {
		return errBadRequest
	}
	out, err := s.guildWhoIs(r.Context(), req.IDs)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"members": out})
}

// routeGuild gắn các đường /v1/guild/* và /internal/guild/*.
func (s *server) routeGuild(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/guild/info", wrap(s.handleGuildInfo))
	mux.HandleFunc("GET /v1/guild/list", wrap(s.handleGuildList))
	mux.HandleFunc("GET /v1/guild/view", wrap(s.handleGuildView))
	post := map[string]struct {
		fn   guildActFn
		need bool
	}{
		"create":   {s.guildCreateAct(), false},
		"join":     {guildJoin, false},
		"apply":    {guildJoin, false},
		"cancel":   {guildCancel, false},
		"approve":  {guildAnswer(true), true},
		"reject":   {guildAnswer(false), true},
		"promote":  {guildMemberCmd("promote"), true},
		"demote":   {guildMemberCmd("demote"), true},
		"transfer": {guildMemberCmd("transfer"), true},
		"kick":     {guildMemberCmd("kick"), true},
		"leave":    {guildLeave, true},
		"disband":  {guildDisband, true},
		"notice":   {guildNotice, true},
		"settings": {guildSettings, true},
		"upgrade":  {guildUpgrade, true},
		"rename":   {guildRename, true},
	}
	for cmd, h := range post {
		mux.HandleFunc("POST /v1/guild/"+cmd, wrap(s.guildAct(h.fn, h.need)))
	}
	mux.HandleFunc("POST /internal/guild/chat", wrap(s.handleInternalGuildChat))
	mux.HandleFunc("POST /internal/guild/points", wrap(s.handleInternalGuildPoints))
	mux.HandleFunc("POST /internal/guild/who", wrap(s.handleInternalGuildWho))
}
