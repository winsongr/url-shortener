CREATE TABLE IF NOT EXISTS urls (
    id            BIGINT       PRIMARY KEY,
    short_code    VARCHAR(12)  NOT NULL,
    long_url      TEXT         NOT NULL,
    long_url_hash VARCHAR(64)  NOT NULL,
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    expires_at    TIMESTAMPTZ,
    is_active     BOOLEAN      NOT NULL DEFAULT TRUE
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_urls_short_code ON urls (short_code);
CREATE        INDEX IF NOT EXISTS idx_urls_long_hash  ON urls (long_url_hash);
CREATE        INDEX IF NOT EXISTS idx_urls_expires_at ON urls (expires_at) WHERE expires_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS click_events (
    id          BIGSERIAL,
    url_id      BIGINT       NOT NULL,
    clicked_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    ip_hash     VARCHAR(64),
    country     VARCHAR(2),
    referer     TEXT,
    user_agent  TEXT
) PARTITION BY RANGE (clicked_at);

CREATE TABLE IF NOT EXISTS click_events_default
    PARTITION OF click_events DEFAULT;

CREATE INDEX IF NOT EXISTS idx_click_events_url_id
    ON click_events (url_id, clicked_at DESC);
