package main

// WebSocket RFC 6455 tối thiểu, chỉ thư viện chuẩn. Phạm vi: khung không phân mảnh (FIN=1), tin nhắn văn bản/nhị phân
// tối đa maxMessage byte, client BẮT BUỘC che dữ liệu (theo RFC), ping/pong/close. Đủ cho giao thức JSON của game.

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	wsGUID       = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxMessage   = 8 << 10 // 8 KB: một lệnh JSON của game không bao giờ vượt quá
	opContinue   = 0x0
	opText       = 0x1
	opBinary     = 0x2
	opClose      = 0x8
	opPing       = 0x9
	opPong       = 0xA
	writeTimeout = 10 * time.Second
	closeWait    = 2 * time.Second // chờ client nhận khung đóng rồi mới ngắt TCP

	// mã đóng riêng của game (RFC 6455: 4000–4999)
	closeReplaced = 4001 // cùng tài khoản đăng nhập ở máy khác: client về màn đăng nhập, không nối lại
)

var errProtocol = errors.New("ws: sai giao thức")

// wsConn: một kết nối đã nâng cấp. Ghi được từ nhiều goroutine (có khóa).
type wsConn struct {
	c     net.Conn
	br    *bufio.Reader
	wmu   sync.Mutex
	limit int // cỡ tin tối đa nhận được; 0 = maxMessage
}

// wsUpgrade kiểm tra yêu cầu nâng cấp, trả 101 và nhận kết nối TCP từ http.Hijacker.
func wsUpgrade(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !headerHasToken(r.Header, "Connection", "upgrade") ||
		!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		r.Header.Get("Sec-WebSocket-Version") != "13" {
		http.Error(w, "cần kết nối WebSocket", http.StatusBadRequest)
		return nil, errProtocol
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if raw, err := base64.StdEncoding.DecodeString(key); err != nil || len(raw) != 16 {
		http.Error(w, "Sec-WebSocket-Key sai", http.StatusBadRequest)
		return nil, errProtocol
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "server không hỗ trợ WebSocket", http.StatusInternalServerError)
		return nil, errProtocol
	}
	c, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n"
	if _, err := c.Write([]byte(resp)); err != nil {
		c.Close()
		return nil, err
	}
	return &wsConn{c: c, br: brw.Reader}, nil
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// readMessage đọc tới khi có tin nhắn dữ liệu. Ping được trả pong ngay; close trả io.EOF.
func (w *wsConn) readMessage() ([]byte, error) {
	for {
		op, payload, err := w.readFrame()
		if err != nil {
			return nil, err
		}
		switch op {
		case opText, opBinary:
			return payload, nil
		case opPing:
			if err := w.writeFrame(opPong, payload); err != nil {
				return nil, err
			}
		case opPong:
			// bỏ qua
		case opClose:
			_ = w.writeFrame(opClose, nil)
			return nil, io.EOF
		default:
			return nil, errProtocol // opContinue (phân mảnh) và opcode lạ không được hỗ trợ
		}
	}
}

func (w *wsConn) readFrame() (byte, []byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(w.br, h[:]); err != nil {
		return 0, nil, err
	}
	fin := h[0]&0x80 != 0
	op := h[0] & 0x0F
	masked := h[1]&0x80 != 0
	n := uint64(h[1] & 0x7F)
	if !fin || op == opContinue {
		return 0, nil, errProtocol
	}
	if !masked {
		return 0, nil, errProtocol // RFC: client phải che dữ liệu
	}
	if op >= opClose && n > 125 {
		return 0, nil, errProtocol // khung điều khiển tối đa 125 byte
	}
	switch n {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(w.br, b[:]); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(w.br, b[:]); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	lim := uint64(maxMessage)
	if w.limit > 0 {
		lim = uint64(w.limit)
	}
	if n > lim {
		return 0, nil, errProtocol
	}
	var mask [4]byte
	if _, err := io.ReadFull(w.br, mask[:]); err != nil {
		return 0, nil, err
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(w.br, payload); err != nil {
		return 0, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return op, payload, nil
}

// writeFrame gửi một khung không che (server -> client).
func (w *wsConn) writeFrame(op byte, payload []byte) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	var hdr [10]byte
	hdr[0] = 0x80 | op
	var hl int
	switch n := len(payload); {
	case n < 126:
		hdr[1] = byte(n)
		hl = 2
	case n <= 0xFFFF:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:], uint16(n))
		hl = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:], uint64(n))
		hl = 10
	}
	_ = w.c.SetWriteDeadline(time.Now().Add(writeTimeout))
	buf := make([]byte, 0, hl+len(payload))
	buf = append(buf, hdr[:hl]...)
	buf = append(buf, payload...)
	_, err := w.c.Write(buf)
	return err
}

func (w *wsConn) writeText(b []byte) error { return w.writeFrame(opText, b) }

func (w *wsConn) setReadDeadline(t time.Time) { _ = w.c.SetReadDeadline(t) }

// sendClose gửi khung đóng kèm mã + lý do, CHƯA ngắt TCP: bên gọi đọc tiếp tới khi client đóng (hoặc hết closeWait).
// Ngắt TCP ngay thì tin cuối có thể mất, và WebSocketPeer của Godot bỏ các tin chưa đọc khi kết nối đã đóng —
// mã đóng (get_close_code) là cách báo chắc chắn tới nơi.
func (w *wsConn) sendClose(code uint16, reason string) error {
	p := binary.BigEndian.AppendUint16(nil, code)
	return w.writeFrame(opClose, append(p, reason...))
}

// closeAndDrain: gửi khung đóng rồi đọc bỏ tới khi client đóng, tối đa closeWait. Chỉ gọi từ goroutine đang đọc.
func (w *wsConn) closeAndDrain(code uint16, reason string) {
	if w.sendClose(code, reason) != nil {
		return
	}
	w.setReadDeadline(time.Now().Add(closeWait))
	for {
		if _, err := w.readMessage(); err != nil {
			return
		}
	}
}

func (w *wsConn) close() {
	_ = w.writeFrame(opClose, nil)
	_ = w.c.Close()
}
