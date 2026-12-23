package main

// Tán gẫu riêng + giao dịch trực tiếp giữa 2 người chơi trong sảnh.
//
// Tán gẫu riêng:
//   client -> rooms : {"t":"whisper","to":ID,"text"}
//   rooms -> người nhận : {"t":"whisper","from":ID,"name","text"}
//   rooms -> người gửi  : {"t":"whisper","to":ID,"name","text","echo":true}   (đã tới; người nhận không online -> error offline)
//
// Giao dịch (phiên giữ ở đây, đổi đồ thật ở server tài khoản POST /internal/trade — account/trade.go):
//   client -> rooms : trade_invite {to} · trade_answer {ok} · trade_offer {items:[{k,id,n}], xu} · trade_lock ·
//                     trade_unlock (bỏ khoá / bỏ xác nhận) · trade_confirm · trade_cancel
//   rooms -> client : trade_invite {from,name} (người được mời: hiện hộp thoại) · trade_wait {to,name} (người mời) ·
//                     trade_open {with,name} · trade_state {mine,theirs,locked:[mình,họ],confirmed:[mình,họ],wait} ·
//                     trade_end {reason: declined|cancel|left|timeout|done|failed, code?}
// Đổi nội dung bàn -> cả hai tự mở khoá. Cả hai khoá -> chờ tradeConfirmWait -> cả hai xác nhận -> đổi một lần.
// Lời mời hết hạn sau tradeInviteTTL. Mỗi người chỉ ở một phiên (mời / được mời / đang đổi).

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"sync"
	"time"
)

const (
	tradeInviteTTL   = 30 * time.Second
	tradeInviteGap   = 3 * time.Second // giữa 2 lời mời của cùng một người (chống quấy rối)
	tradeConfirmWait = 5 * time.Second
	tradeMaxItems    = 8
	tradeMaxStock    = 9999
	tradeMaxXu       = 1_000_000_000
)

var (
	errOffline    codeErr = "offline"
	errSelf       codeErr = "self"
	errBusy       codeErr = "busy"
	errNoTrade    codeErr = "no_trade"
	errBadOffer   codeErr = "bad_offer"
	errTradeEmpty codeErr = "trade_empty"
	errNotYet     codeErr = "not_yet"
	errInviteFast codeErr = "invite_too_fast"
)

// Mã món: như mã trong Siêu Thị (account/catalog.json) — có chữ hoa và dài tới 25 ký tự ("blur_Blur_LittleMermaid01",
// "A02_10_0001"), nên KHÔNG dùng idPattern của phòng (chỉ chữ thường). Server tài khoản kiểm lại mã theo danh mục.
var tradeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_]{0,39}$`)

type TradeGood struct {
	K  string `json:"k"`
	ID string `json:"id"`
	N  int64  `json:"n"`
}

type TradeOffer struct {
	Items []TradeGood `json:"items"`
	Xu    int64       `json:"xu"`
}

func (o TradeOffer) empty() bool { return len(o.Items) == 0 && o.Xu == 0 }

// valid: kiểm hình thức (server tài khoản kiểm lại mã món và hồ sơ khi chốt)
func (o TradeOffer) valid() bool {
	if len(o.Items) > tradeMaxItems || o.Xu < 0 || o.Xu > tradeMaxXu {
		return false
	}
	seen := map[string]bool{}
	for _, g := range o.Items {
		if (g.K != "own" && g.K != "stock") || !tradeIDPattern.MatchString(g.ID) || g.N < 1 || g.N > tradeMaxStock ||
			(g.K == "own" && g.N != 1) || seen[g.K+":"+g.ID] {
			return false
		}
		seen[g.K+":"+g.ID] = true
	}
	return true
}

// TradeSettler chốt giao dịch ở server tài khoản; trả mã lỗi (vd "not_enough", "owned") hoặc nil.
// tid = mã phiên: gọi lại cùng tid thì server tài khoản không đổi đồ lần hai (account/trade.go, bảng trade_log).
type TradeSettler func(ctx context.Context, tid string, a, b int64, giveA, giveB TradeOffer) error

type tradeSess struct {
	tid       string      // mã phiên gửi cho server tài khoản (chống đổi đồ hai lần khi gọi lại)
	p         [2]*Session // 0 = người mời, 1 = người được mời
	open      bool        // đã chấp nhận
	invited   time.Time
	offer     [2]TradeOffer
	locked    [2]bool
	confirmed [2]bool
	waitUntil time.Time
	settling  bool
}

func (t *tradeSess) side(s *Session) int {
	if t.p[0] == s {
		return 0
	}
	return 1
}

func (t *tradeSess) changed() {
	t.locked = [2]bool{}
	t.confirmed = [2]bool{}
	t.waitUntil = time.Time{}
}

type TradeRelay struct {
	hub    *Hub
	settle TradeSettler
	now    func() time.Time
	mu     sync.Mutex
	by     map[*Session]*tradeSess
}

func NewTradeRelay(h *Hub, settle TradeSettler) *TradeRelay {
	return &TradeRelay{hub: h, settle: settle, now: time.Now, by: map[*Session]*tradeSess{}}
}

// online: phiên đang nối của tài khoản id (nil = không online)
func (h *Hub) online(id int64) *Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[id]
}

// ---------------------------------------------------------------- tán gẫu riêng

func (h *Hub) Whisper(s *Session, to int64, text string, now time.Time) error {
	text = cleanText(text, maxChatRunes)
	if text == "" {
		return errEmptyChat
	}
	if to == s.ID {
		return errSelf
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if now.Sub(s.lastChat) < chatInterval {
		return errChatFast
	}
	o := h.sessions[to]
	if o == nil {
		return errOffline
	}
	s.lastChat = now
	h.sendLocked(o, map[string]any{"t": "whisper", "from": s.ID, "name": s.Name, "text": text})
	h.sendLocked(s, map[string]any{"t": "whisper", "to": o.ID, "name": o.Name, "text": text, "echo": true})
	return nil
}

// ---------------------------------------------------------------- giao dịch

func (r *TradeRelay) Dispatch(s *Session, typ string, m inMsg) (bool, error) {
	switch typ {
	case "trade_invite":
		return true, r.Invite(s, m.To)
	case "trade_answer":
		return true, r.Answer(s, m.OK)
	case "trade_offer":
		return true, r.Offer(s, TradeOffer{Items: m.Items, Xu: m.Xu})
	case "trade_lock":
		return true, r.Lock(s)
	case "trade_unlock":
		return true, r.Unlock(s)
	case "trade_confirm":
		return true, r.Confirm(s)
	case "trade_cancel":
		r.end(s, "cancel")
		return true, nil
	}
	return false, nil
}

// newTradeID: mã phiên ngẫu nhiên 32 chữ số hex.
func newTradeID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func (r *TradeRelay) Invite(s *Session, to int64) error {
	if to == s.ID {
		return errSelf
	}
	o := r.hub.online(to)
	if o == nil {
		return errOffline
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweepLocked()
	if r.by[s] != nil || r.by[o] != nil {
		return errBusy
	}
	now := r.now()
	if !s.lastInvite.IsZero() && now.Sub(s.lastInvite) < tradeInviteGap {
		return errInviteFast
	}
	s.lastInvite = now
	t := &tradeSess{tid: newTradeID(), p: [2]*Session{s, o}, invited: now}
	r.by[s], r.by[o] = t, t
	r.hub.Send(o, map[string]any{"t": "trade_invite", "from": s.ID, "name": s.Name})
	r.hub.Send(s, map[string]any{"t": "trade_wait", "to": o.ID, "name": o.Name})
	return nil
}

func (r *TradeRelay) Answer(s *Session, ok bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweepLocked()
	t := r.by[s]
	if t == nil || t.open || t.p[1] != s {
		return errNoTrade
	}
	if !ok {
		r.closeLocked(t, "declined", "")
		return nil
	}
	t.open = true
	for i, p := range t.p {
		o := t.p[1-i]
		r.hub.Send(p, map[string]any{"t": "trade_open", "with": o.ID, "name": o.Name})
	}
	r.stateLocked(t)
	return nil
}

func (r *TradeRelay) Offer(s *Session, o TradeOffer) error {
	if !o.valid() {
		return errBadOffer
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.by[s]
	if t == nil || !t.open || t.settling {
		return errNoTrade
	}
	t.offer[t.side(s)] = o
	t.changed()
	r.stateLocked(t)
	return nil
}

func (r *TradeRelay) Lock(s *Session) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.by[s]
	if t == nil || !t.open || t.settling {
		return errNoTrade
	}
	if t.offer[0].empty() && t.offer[1].empty() {
		return errTradeEmpty
	}
	i := t.side(s)
	if t.locked[i] {
		return nil
	}
	t.locked[i] = true
	if t.locked[0] && t.locked[1] {
		t.waitUntil = r.now().Add(tradeConfirmWait)
	}
	r.stateLocked(t)
	return nil
}

// Unlock: bỏ khoá / bỏ xác nhận của mình -> cả hai bên mở khoá lại (như khi đổi đồ trên bàn).
// Trong lúc đang chốt ở server tài khoản thì không bỏ được nữa (đồ đã đổi hoặc sắp đổi).
func (r *TradeRelay) Unlock(s *Session) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.by[s]
	if t == nil || !t.open || t.settling {
		return errNoTrade
	}
	t.changed()
	r.stateLocked(t)
	return nil
}

func (r *TradeRelay) Confirm(s *Session) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.by[s]
	if t == nil || !t.open || t.settling {
		return errNoTrade
	}
	if !(t.locked[0] && t.locked[1]) || r.now().Before(t.waitUntil) {
		return errNotYet
	}
	t.confirmed[t.side(s)] = true
	r.stateLocked(t)
	if !(t.confirmed[0] && t.confirmed[1]) {
		return nil
	}
	t.settling = true
	a, b, ga, gb, tid := t.p[0].ID, t.p[1].ID, t.offer[0], t.offer[1], t.tid
	go func() {
		// Mạng chập chờn / server tài khoản chậm: gọi lại CÙNG tid. Lần gọi trước có thể đã ghi xong,
		// server tài khoản thấy tid cũ thì trả OK mà không đổi đồ lần nữa (account/trade.go).
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			err = r.settle(ctx, tid, a, b, ga, gb)
			cancel()
			if err == nil || (err.Error() != "trade_server_down" && err.Error() != "no_trade_server") {
				break
			}
			time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.by[t.p[0]] != t { // đã huỷ (rời mạng) trong lúc chốt — kết quả vẫn được ghi ở server tài khoản
			return
		}
		if err == nil {
			r.closeLocked(t, "done", "")
			return
		}
		log.Printf("trade %d<->%d: %v", a, b, err)
		t.settling = false
		t.changed()
		for _, p := range t.p {
			r.hub.Send(p, map[string]any{"t": "error", "op": "trade_confirm", "code": err.Error()})
		}
		r.stateLocked(t)
	}()
	return nil
}

// Leave: ngắt kết nối -> huỷ phiên (bên kia nhận trade_end left)
func (r *TradeRelay) Leave(s *Session) { r.end(s, "left") }

func (r *TradeRelay) end(s *Session, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := r.by[s]; t != nil && !t.settling {
		r.closeLocked(t, reason, "")
	}
}

func (r *TradeRelay) closeLocked(t *tradeSess, reason, code string) {
	for _, p := range t.p {
		if r.by[p] == t {
			delete(r.by, p)
		}
		msg := map[string]any{"t": "trade_end", "reason": reason}
		if code != "" {
			msg["code"] = code
		}
		r.hub.Send(p, msg)
	}
}

// sweepLocked: lời mời quá hạn
func (r *TradeRelay) sweepLocked() {
	now := r.now()
	for _, t := range r.by {
		if !t.open && now.Sub(t.invited) > tradeInviteTTL {
			r.closeLocked(t, "timeout", "")
		}
	}
}

func (r *TradeRelay) Sweep() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweepLocked()
}

func (r *TradeRelay) stateLocked(t *tradeSess) {
	wait := 0.0
	if d := t.waitUntil.Sub(r.now()); d > 0 {
		wait = d.Seconds()
	}
	for i, p := range t.p {
		r.hub.Send(p, map[string]any{"t": "trade_state", "mine": offerJSON(t.offer[i]), "theirs": offerJSON(t.offer[1-i]),
			"locked": []bool{t.locked[i], t.locked[1-i]}, "confirmed": []bool{t.confirmed[i], t.confirmed[1-i]}, "wait": wait})
	}
}

func offerJSON(o TradeOffer) map[string]any {
	items := o.Items
	if items == nil {
		items = []TradeGood{}
	}
	return map[string]any{"items": items, "xu": o.Xu}
}

// ---------------------------------------------------------------- gọi server tài khoản

// accountSettler: POST <ACCOUNT_URL>/internal/trade (mạng nội bộ, khoá MATCHD_SECRET)
func accountSettler(base, secret string) TradeSettler {
	cl := &http.Client{Timeout: 8 * time.Second}
	return func(ctx context.Context, tid string, a, b int64, giveA, giveB TradeOffer) error {
		if base == "" || secret == "" {
			return codeErr("no_trade_server")
		}
		for _, o := range []*TradeOffer{&giveA, &giveB} {
			if o.Items == nil {
				o.Items = []TradeGood{}
			}
		}
		body, _ := json.Marshal(map[string]any{"tid": tid, "a": a, "b": b, "give_a": giveA, "give_b": giveB})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/internal/trade", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Secret", secret)
		res, err := cl.Do(req)
		if err != nil {
			return codeErr("trade_server_down")
		}
		defer res.Body.Close()
		if res.StatusCode == http.StatusOK {
			return nil
		}
		var e struct {
			Code string `json:"code"`
		}
		if json.NewDecoder(res.Body).Decode(&e) == nil && e.Code != "" {
			return codeErr(e.Code)
		}
		return codeErr(fmt.Sprintf("http_%d", res.StatusCode))
	}
}
