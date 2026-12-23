-- Hạn mức tăng của hồ sơ game (guard.go): tích theo THỜI GIAN chứ không theo số lần lưu.
-- {"s": lúc mở hạn mức, "t": lúc tính lần cuối, "l": {"coins": còn được tăng, "coins@d": còn trong ngày, ...}}
ALTER TABLE profiles ADD COLUMN guard JSONB NOT NULL DEFAULT '{}';
