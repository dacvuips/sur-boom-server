-- Bạn bè (account/friends.go): mỗi tình bạn ghi 2 dòng (a->b và b->a) cho dễ liệt kê.
CREATE TABLE IF NOT EXISTS friends (
	account_id BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	friend_id  BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (account_id, friend_id)
);

-- Lời mời kết bạn đang chờ trả lời.
CREATE TABLE IF NOT EXISTS friend_requests (
	from_id    BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	to_id      BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (from_id, to_id)
);
CREATE INDEX IF NOT EXISTS friend_requests_to_idx ON friend_requests(to_id);
