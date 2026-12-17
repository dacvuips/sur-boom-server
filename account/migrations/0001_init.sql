-- Tài khoản người chơi Bóng Nước Đại Náo, phiên đăng nhập, hồ sơ (xu, đồ, hạng), nhật ký.

CREATE TABLE accounts (
    id                  BIGSERIAL   PRIMARY KEY,
    username            TEXT        NOT NULL UNIQUE,        -- luôn chữ thường, ^[a-z0-9_]{3,20}$
    password_hash       TEXT        NOT NULL,               -- argon2id(HMAC(pepper, mật khẩu))
    nickname            TEXT,                               -- biệt danh, chọn sau khi đăng ký
    character           TEXT        NOT NULL DEFAULT '',    -- nhân vật khởi đầu
    status              TEXT        NOT NULL DEFAULT 'active', -- active | banned
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_ip          TEXT        NOT NULL DEFAULT '',
    last_login_at       TIMESTAMPTZ,
    last_login_ip       TEXT        NOT NULL DEFAULT '',
    password_changed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- Biệt danh không trùng (không phân biệt hoa thường).
CREATE UNIQUE INDEX accounts_nickname_uq ON accounts (lower(nickname)) WHERE nickname IS NOT NULL;

-- Refresh token: chỉ lưu HMAC, token gốc nằm ở máy người chơi. Đổi token mỗi lần refresh; token cũ bị dùng lại
-- (dấu hiệu bị đánh cắp) -> thu hồi mọi phiên của tài khoản.
CREATE TABLE sessions (
    id           BIGSERIAL   PRIMARY KEY,
    account_id   BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    token_hash   BYTEA       NOT NULL UNIQUE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at   TIMESTAMPTZ NOT NULL,
    revoked_at   TIMESTAMPTZ,
    ip           TEXT        NOT NULL DEFAULT '',
    user_agent   TEXT        NOT NULL DEFAULT ''
);
CREATE INDEX sessions_account_idx ON sessions (account_id);
CREATE INDEX sessions_expires_idx ON sessions (expires_at);

-- Hồ sơ: JSON của game (scripts/save_data.gd). rev tăng mỗi lần lưu — 2 máy cùng lưu thì máy chậm hơn nhận 409.
CREATE TABLE profiles (
    account_id  BIGINT      PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    rev         BIGINT      NOT NULL DEFAULT 0,
    data        JSONB       NOT NULL DEFAULT '{}',
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Lần lưu hồ sơ bị server cắt bớt (tăng xu / cấp quá nhanh, tự cộng Coin...). Chỉ thêm, để tra gian lận.
CREATE TABLE profile_violations (
    id          BIGSERIAL   PRIMARY KEY,
    account_id  BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    detail      JSONB       NOT NULL,
    ip          TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX profile_violations_account_idx ON profile_violations (account_id, created_at DESC);

CREATE TABLE login_history (
    id          BIGSERIAL   PRIMARY KEY,
    account_id  BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    ok          BOOLEAN     NOT NULL,
    method      TEXT        NOT NULL DEFAULT 'password',   -- password | refresh
    ip          TEXT        NOT NULL DEFAULT '',
    user_agent  TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX login_history_account_idx ON login_history (account_id, created_at DESC);
