CREATE TABLE IF NOT EXISTS requests (
    id         UUID PRIMARY KEY,
    user_id    TEXT NOT NULL,
    payload    JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_requests_user_created
    ON requests (user_id, created_at DESC);
