-- Một tài khoản = một thiết bị đang chơi: đăng nhập máy mới thì mọi token cấp trước thời điểm này hết hiệu lực.
ALTER TABLE accounts ADD COLUMN session_epoch TIMESTAMPTZ NOT NULL DEFAULT to_timestamp(0);
