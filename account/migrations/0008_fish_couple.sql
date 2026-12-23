-- Câu cá (event_fish.go): điểm + cá to nhất của từng người trong tháng (tháng theo giờ Việt Nam, vd 2026-12)
CREATE TABLE fish_month (
    month       TEXT        NOT NULL,
    account_id  BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    points      INT         NOT NULL DEFAULT 0,
    fish        INT         NOT NULL DEFAULT 0,
    best_kind   TEXT        NOT NULL DEFAULT '',
    best_cm     INT         NOT NULL DEFAULT 0,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),   -- lúc đạt số điểm này: bằng điểm thì ai đạt trước đứng trên
    PRIMARY KEY (month, account_id)
);
CREATE INDEX fish_month_points ON fish_month(month, points DESC, updated_at);
CREATE INDEX fish_month_big ON fish_month(month, best_cm DESC);

-- Cặp đôi (couple.go): mỗi cặp 2 dòng (a->b, b->a) như friends; khoá chính bảo đảm mỗi người một nửa
CREATE TABLE couples (
    account_id  BIGINT      PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    partner_id  BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    ring        TEXT        NOT NULL,
    since       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (account_id <> partner_id)
);
CREATE TABLE couple_requests (         -- lời ngỏ: nhẫn đã rời túi người gửi, nằm ở đây tới khi có câu trả lời
    from_id     BIGINT      PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    to_id       BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    ring        TEXT        NOT NULL,
    back        BOOLEAN     NOT NULL DEFAULT false,   -- true = bị từ chối: người gửi bấm lấy lại nhẫn
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (from_id <> to_id)
);
CREATE INDEX couple_requests_to ON couple_requests(to_id) WHERE NOT back;
