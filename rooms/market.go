package main

// Chợ / ví realtime: server tài khoản (account/) đổi tiền, đồ, tin đăng trong Postgres rồi pg_notify kênh
// "bom_market" (phát khi giao dịch commit). Server phòng LISTEN kênh đó và đẩy tin tới người chơi:
//   payload {"to": 0, "msg": {...}}  -> mọi người đang mở Chợ (đã gửi {"t":"market_sub"})
//   payload {"to": id, "msg": {...}} -> riêng tài khoản id (số dư đổi, hộp thu có tiền...), dù có mở Chợ hay không
//   payload {"to": -1, "tos": [id...], "msg": {...}} -> những tài khoản đó (tin hội {"t":"guild"}, guild.go)
// Tin client nhận:
//   {"t":"market","ev":"new","listing":{...},"title":"..."}  món mới đăng
//   {"t":"market","ev":"qty","id":N,"n":còn,"v":version}     có người mua bớt
//   {"t":"market","ev":"gone","id":N}                         đã bán hết / gỡ / hết hạn
//   {"t":"market","ev":"stall","seller":"u1","title":"..."}  đổi chủ đề gian hàng
//   {"t":"market","ev":"resync"}                              server phòng vừa nối lại database: tải lại chợ
//   {"t":"wallet","rev":R,"coins":..,"xu":..,"cash":..}       số dư của mình đổi (hồ sơ rev R)
//   {"t":"market_mail","xu":..,"goods":N,"sold"?:{id,n,xu}}   hộp thu của mình đổi (vừa bán được hàng...)

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const marketChannel = "bom_market"

type MarketRelay struct {
	hub  *Hub
	mu   sync.Mutex
	subs map[*Session]struct{}
}

func NewMarketRelay(h *Hub) *MarketRelay {
	return &MarketRelay{hub: h, subs: map[*Session]struct{}{}}
}

func (m *MarketRelay) Sub(s *Session) {
	m.mu.Lock()
	m.subs[s] = struct{}{}
	m.mu.Unlock()
}

func (m *MarketRelay) Unsub(s *Session) {
	m.mu.Lock()
	delete(m.subs, s)
	m.mu.Unlock()
}

// Deliver chuyển một payload NOTIFY tới người nhận.
func (m *MarketRelay) Deliver(payload string) {
	var n struct {
		To  int64           `json:"to"`
		Tos []int64         `json:"tos"` // nhiều người nhận (tin hội: account/guild.go gửi kèm "to": -1)
		Msg json.RawMessage `json:"msg"`
	}
	if json.Unmarshal([]byte(payload), &n) != nil || len(n.Msg) == 0 {
		return
	}
	if len(n.Tos) > 0 {
		m.hub.sendRawToMany(n.Tos, n.Msg)
		return
	}
	if n.To != 0 {
		m.hub.sendRawTo(n.To, n.Msg)
		return
	}
	m.broadcast(n.Msg)
}

func (m *MarketRelay) broadcast(raw []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for s := range m.subs {
		if !m.hub.sendRawIfLive(s, raw) { // đã ngắt / bị máy khác thay: bỏ đăng ký
			delete(m.subs, s)
		}
	}
}

// sendRawTo gửi tin (đã là JSON) cho phiên đang online của tài khoản id.
func (h *Hub) sendRawTo(id int64, raw []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.sessions[id]; s != nil {
		h.pushLocked(s, raw)
	}
}

// sendRawIfLive gửi nếu phiên còn là phiên đang online của tài khoản; trả false nếu không.
func (h *Hub) sendRawIfLive(s *Session, raw []byte) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.ID] != s {
		return false
	}
	h.pushLocked(s, raw)
	return true
}

func (h *Hub) pushLocked(s *Session, raw []byte) {
	select {
	case s.out <- raw:
	default:
		s.kick() // đọc chậm: ngắt như các tin khác
	}
}

// listenMarket giữ một kết nối LISTEN; mất kết nối thì nối lại và báo client "resync" (có thể đã lỡ tin).
func listenMarket(ctx context.Context, pool *pgxpool.Pool, m *MarketRelay) {
	first := true
	for ctx.Err() == nil {
		err := func() error {
			conn, err := pool.Acquire(ctx)
			if err != nil {
				return err
			}
			defer conn.Release()
			if _, err := conn.Exec(ctx, "LISTEN "+marketChannel); err != nil {
				return err
			}
			if !first {
				m.broadcast([]byte(`{"t":"market","ev":"resync"}`))
			}
			first = false
			for {
				n, err := conn.Conn().WaitForNotification(ctx)
				if err != nil {
					return err
				}
				m.Deliver(n.Payload)
			}
		}()
		if ctx.Err() != nil {
			return
		}
		log.Printf("rooms: LISTEN %s: %v — thử lại sau 2 giây", marketChannel, err)
		time.Sleep(2 * time.Second)
	}
}
