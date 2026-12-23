-- Event (event.go): điểm danh, nhiệm vụ. Tiến độ do server giữ, KHÔNG nằm trong hồ sơ game gửi lên.
CREATE TABLE event_state (            -- tiến độ dài hạn của từng event: daily | quest | boost
    account_id  BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    event       TEXT        NOT NULL,
    data        JSONB       NOT NULL DEFAULT '{}',
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, event)
);

CREATE TABLE event_daily (            -- số liệu trong ngày (ngày theo giờ Việt Nam)
    account_id  BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    day         DATE        NOT NULL,
    online_sec  INT         NOT NULL DEFAULT 0,
    last_ping   TIMESTAMPTZ,
    matches     INT         NOT NULL DEFAULT 0,
    wins        INT         NOT NULL DEFAULT 0,
    kills       INT         NOT NULL DEFAULT 0,
    boxes       INT         NOT NULL DEFAULT 0,
    rescues     INT         NOT NULL DEFAULT 0,
    PRIMARY KEY (account_id, day)
);

CREATE TABLE event_match_log (        -- trận đã tính (server phòng gọi lại cùng mã thì bỏ)
    mid         TEXT        PRIMARY KEY,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
