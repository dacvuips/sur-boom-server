-- Hội / bang hội (account/guild.go). Client: scripts/social/guild_service.gd (đặc tả) + guild_local.gd (bản mô phỏng).
CREATE TABLE IF NOT EXISTS guilds (
	gid        BIGSERIAL   PRIMARY KEY,
	name       TEXT        NOT NULL,
	name_key   TEXT        NOT NULL,                                    -- tên viết thường (Go strings.ToLower): không trùng
	mark       JSONB       NOT NULL DEFAULT '{"f":1,"fc":9,"s":0,"sc":15}', -- biểu tượng {f, fc, s, sc}
	intro      TEXT        NOT NULL DEFAULT '',
	open       BOOLEAN     NOT NULL DEFAULT true,                       -- true = Tự do vào, false = phải duyệt đơn
	notice     TEXT        NOT NULL DEFAULT '',
	notice_at  TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	renamed_at TIMESTAMPTZ,
	points     BIGINT      NOT NULL DEFAULT 0,
	tier       INT         NOT NULL DEFAULT 1                           -- mức sức chứa (GuildService.CAPS)
);
-- tên hội không trùng, không phân biệt hoa thường. Hạ chữ ở Go chứ không dùng lower() của Postgres: với locale C
-- lower() chỉ hạ chữ ASCII ("THỦY TẶC" và "thủy tặc" sẽ thành 2 tên khác nhau).
CREATE UNIQUE INDEX IF NOT EXISTS guilds_name_idx ON guilds (name_key);
CREATE INDEX IF NOT EXISTS guilds_points_idx ON guilds (points DESC);

-- Mỗi người ở tối đa một hội.
CREATE TABLE IF NOT EXISTS guild_members (
	account_id BIGINT      PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
	gid        BIGINT      NOT NULL REFERENCES guilds(gid) ON DELETE CASCADE,
	role       TEXT        NOT NULL CHECK (role IN ('master', 'vice', 'member')),
	contrib    BIGINT      NOT NULL DEFAULT 0,
	joined_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS guild_members_gid_idx ON guild_members (gid);
-- mỗi hội đúng một hội trưởng
CREATE UNIQUE INDEX IF NOT EXISTS guild_members_master_idx ON guild_members (gid) WHERE role = 'master';

-- Đơn xin vào hội "Duyệt": mỗi người một đơn.
CREATE TABLE IF NOT EXISTS guild_requests (
	account_id BIGINT      PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
	gid        BIGINT      NOT NULL REFERENCES guilds(gid) ON DELETE CASCADE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS guild_requests_gid_idx ON guild_requests (gid);

-- Tên cũ (đã viết thường) của hội vừa đổi tên / giải tán: hội khác chưa được lấy tới `until`.
CREATE TABLE IF NOT EXISTS guild_old_names (
	name  TEXT        PRIMARY KEY,
	until TIMESTAMPTZ NOT NULL
);

-- Chat hội (server phòng gửi qua /internal/guild/chat): giữ ~100 dòng cuối mỗi hội.
CREATE TABLE IF NOT EXISTS guild_chat (
	id         BIGSERIAL   PRIMARY KEY,
	gid        BIGINT      NOT NULL REFERENCES guilds(gid) ON DELETE CASCADE,
	account_id BIGINT      NOT NULL,
	name       TEXT        NOT NULL,
	text       TEXT        NOT NULL,
	at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS guild_chat_gid_idx ON guild_chat (gid, id);

-- Trận đã cộng điểm hội (mã trận của server phòng): gọi lại cùng mã thì không cộng lần hai.
CREATE TABLE IF NOT EXISTS guild_points_log (
	mid        TEXT        PRIMARY KEY,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
