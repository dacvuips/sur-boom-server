-- Mỗi phiên giao dịch 2 người chỉ được ghi MỘT lần: server phòng gửi lại cùng trade_id khi gọi lại
-- (hết giờ / mạng chập chờn) thì lần sau không đổi đồ thêm lần nữa — xem account/trade.go, rooms/trade.go.
CREATE TABLE trade_log (
    trade_id   TEXT        PRIMARY KEY,
    a_id       BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    b_id       BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
