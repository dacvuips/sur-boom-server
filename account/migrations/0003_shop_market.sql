-- Siêu Thị, ví và Chợ do server giữ: game gọi API, server kiểm giá (catalog.json), trừ tiền, thêm đồ trong một giao dịch.

-- Nhật ký mọi thay đổi tiền / đồ do server làm (chỉ thêm). delta_* = thay đổi trong HỒ SƠ người đó (💧 coins, Xu, Coin).
CREATE TABLE shop_ledger (
    id          BIGSERIAL   PRIMARY KEY,
    account_id  BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    kind        TEXT        NOT NULL,   -- shop_buy | shop_sell | exchange | topup | market_post | market_cancel | market_buy | market_claim | market_expire
    item        TEXT        NOT NULL DEFAULT '',
    qty         INT         NOT NULL DEFAULT 0,
    d_coins     BIGINT      NOT NULL DEFAULT 0,
    d_xu        BIGINT      NOT NULL DEFAULT 0,
    d_cash      BIGINT      NOT NULL DEFAULT 0,
    listing_id  BIGINT,
    other_id    BIGINT,                 -- người bán / người mua bên kia (chợ)
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX shop_ledger_account_idx ON shop_ledger (account_id, created_at DESC);

-- Tin đăng bán ở Chợ. Đồ bị giữ khỏi hồ sơ người bán khi đăng; giá tính bằng Xu cho MỘT đơn vị.
CREATE TABLE market_listings (
    id          BIGSERIAL   PRIMARY KEY,
    seller_id   BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    kind        TEXT        NOT NULL,   -- own | stock
    item        TEXT        NOT NULL,   -- mã món trong Siêu Thị (own) / mã túi (stock)
    qty         INT         NOT NULL CHECK (qty >= 0),
    price       BIGINT      NOT NULL CHECK (price > 0),
    pitch       TEXT        NOT NULL DEFAULT '',
    status      TEXT        NOT NULL DEFAULT 'open',   -- open | sold | cancelled | expired
    version     INT         NOT NULL DEFAULT 1,        -- tăng mỗi lần đổi (mua bớt, huỷ...)
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL
);
CREATE INDEX market_listings_open_idx ON market_listings (created_at DESC) WHERE status = 'open';
CREATE INDEX market_listings_seller_idx ON market_listings (seller_id) WHERE status = 'open';

-- Chủ đề gian hàng.
CREATE TABLE market_stalls (
    account_id  BIGINT      PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    title       TEXT        NOT NULL DEFAULT ''
);

-- Hộp thu: tiền bán được (đã trừ phí) và đồ trả về (tin hết hạn / huỷ khi đã có món đó).
CREATE TABLE market_mail (
    account_id  BIGINT      PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    xu          BIGINT      NOT NULL DEFAULT 0
);
CREATE TABLE market_mail_goods (
    id          BIGSERIAL   PRIMARY KEY,
    account_id  BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    kind        TEXT        NOT NULL,
    item        TEXT        NOT NULL,
    qty         INT         NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX market_mail_goods_account_idx ON market_mail_goods (account_id);
