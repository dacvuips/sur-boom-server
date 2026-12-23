package main

// Hội ở server phòng: chat hội + điểm hội sau trận. Dữ liệu hội nằm ở server tài khoản (account/guild.go).
//
//	client -> rooms : {"t":"gchat","text"}                 ≤ guildChatMax ký tự, 1 tin/giây (như chat sảnh)
//	rooms -> account: POST /internal/guild/chat {id, text} -> {to: [id thành viên], msg}   (lưu dòng chat, ~100 dòng cuối)
//	rooms -> client : {"t":"gchat", id, name, text, at}    cho mọi thành viên đang online, kể cả người gửi
//	lỗi             : {"t":"error","op":"gchat","code": no_guild | empty | too_long | chat_too_fast | guild_server_down}
//
// Trận theo luật game (matchd) kết thúc: matchd gửi {"t":"over","mid","win":[chỗ thắng]} -> mỗi người còn trong phòng
// +guildPtsPlay điểm hội, người thắng +guildPtsWin (POST /internal/guild/points; cùng mid chỉ cộng một lần).
// Phòng ít hơn guildMinHumans người thật (một mình đánh máy) thì không cộng — tránh cày điểm hội.
//
// Tin {"t":"guild","ev":...} (có đơn mới, được nhận, bị đuổi...) đến từ pg_notify của server tài khoản (market.go: "tos").

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	guildChatMax   = 80
	guildPtsPlay   = 1
	guildPtsWin    = 3
	guildMinHumans = 2
)

// runNonce: ghép vào mã trận gửi server tài khoản — mã trận (mã phòng + số đếm) lặp lại sau khi server phòng khởi động lại.
var runNonce = strconv.FormatInt(time.Now().UnixNano(), 36)

// GuildBackend: đường tới server tài khoản (accountGuild); test dùng bản giả.
type GuildBackend interface {
	Chat(ctx context.Context, id int64, text string) (to []int64, msg json.RawMessage, err error)
	Points(ctx context.Context, mid string, pts map[int64]int) error
}

// gchatAllowed: giới hạn 1 tin chat hội / giây mỗi người.
func (h *Hub) gchatAllowed(s *Session, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if now.Sub(s.lastGChat) < chatInterval {
		return false
	}
	s.lastGChat = now
	return true
}

// sendRawToMany gửi một tin (đã là JSON) cho mọi tài khoản trong ids đang online.
func (h *Hub) sendRawToMany(ids []int64, raw []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range ids {
		if s := h.sessions[id]; s != nil {
			h.pushLocked(s, raw)
		}
	}
}

func (s *server) guildChat(sess *Session, text string, now time.Time) error {
	if s.guild == nil {
		return codeErr("guild_server_down")
	}
	if utf8.RuneCountInString(strings.TrimSpace(text)) > guildChatMax {
		return codeErr("too_long")
	}
	text = cleanText(text, guildChatMax)
	if text == "" {
		return codeErr("empty")
	}
	if !s.hub.gchatAllowed(sess, now) {
		return errChatFast
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	to, msg, err := s.guild.Chat(ctx, sess.ID, text)
	if err != nil {
		return err
	}
	s.hub.sendRawToMany(to, msg)
	return nil
}

// matchPoints: điểm hội của từng người còn trong phòng khi trận kết thúc (gọi khi đang giữ h.mu).
func matchPoints(r *Room, win []int) map[int64]int {
	if len(r.slots) < guildMinHumans {
		return nil
	}
	won := map[int]bool{}
	for _, w := range win {
		won[w] = true
	}
	pts := map[int64]int{}
	for _, m := range r.Members {
		slot, ok := r.slots[m.ID]
		if !ok {
			continue
		}
		if won[slot] {
			pts[m.ID] = guildPtsWin
		} else {
			pts[m.ID] = guildPtsPlay
		}
	}
	return pts
}

// accountGuild: gọi server tài khoản qua mạng nội bộ, khoá MATCHD_SECRET (như accountSettler của trade.go).
type accountGuild struct {
	base, secret string
	cl           *http.Client
}

func newAccountGuild(base, secret string) *accountGuild {
	if base == "" || secret == "" {
		return nil
	}
	return &accountGuild{base: base, secret: secret, cl: &http.Client{Timeout: 5 * time.Second}}
}

func (g *accountGuild) post(ctx context.Context, path string, body any, out any) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Secret", g.secret)
	res, err := g.cl.Do(req)
	if err != nil {
		return codeErr("guild_server_down")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var e struct {
			Code string `json:"code"`
		}
		if json.NewDecoder(res.Body).Decode(&e) == nil && e.Code != "" {
			return codeErr(e.Code)
		}
		return codeErr(fmt.Sprintf("http_%d", res.StatusCode))
	}
	if out != nil {
		return json.NewDecoder(res.Body).Decode(out)
	}
	return nil
}

func (g *accountGuild) Chat(ctx context.Context, id int64, text string) ([]int64, json.RawMessage, error) {
	var out struct {
		To  []int64         `json:"to"`
		Msg json.RawMessage `json:"msg"`
	}
	if err := g.post(ctx, "/internal/guild/chat", map[string]any{"id": id, "text": text}, &out); err != nil {
		return nil, nil, err
	}
	return out.To, out.Msg, nil
}

func (g *accountGuild) Points(ctx context.Context, mid string, pts map[int64]int) error {
	players := make([]map[string]any, 0, len(pts))
	for id, p := range pts {
		players = append(players, map[string]any{"id": id, "pts": p})
	}
	return g.post(ctx, "/internal/guild/points", map[string]any{"mid": mid, "players": players}, nil)
}
