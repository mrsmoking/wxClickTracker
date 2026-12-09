-- Click tracking schema v1. See docs/data-model.md for the rationale.
-- NOTE: statements are split on semicolons (x-multi-statement), so never put one inside a comment.
-- Applied by golang-migrate (docker compose service `migrate`). Tables are
-- created in the database of the connection (`tracking`).

-- Raw clicks: one row per verified request to /click (bots included, flagged).
CREATE TABLE clicks
(
    event_id          UUID,
    received_at       DateTime64(3, 'UTC') CODEC(Delta, ZSTD(1)),
    contract_version  UInt8,

    account_id        UInt64,
    contact_id        UInt64,
    message_id        UInt64,
    channel           LowCardinality(String),
    link_generated_at Nullable(DateTime('UTC')) CODEC(Delta, ZSTD(1)),
    -- Derived, not stored: saves ~4 bytes/row and can never disagree with its inputs.
    seconds_to_click  Nullable(UInt32) ALIAS if(isNull(link_generated_at), NULL,
                          toUInt32(greatest(0, dateDiff('second', link_generated_at, received_at)))),

    target_url        String CODEC(ZSTD(3)),
    target_host       LowCardinality(String),
    target_path       String CODEC(ZSTD(3)),

    method            LowCardinality(String),
    ip_trunc          IPv6,
    country           LowCardinality(String),
    user_agent        String CODEC(ZSTD(3)),
    device_type       LowCardinality(String),
    os                LowCardinality(String),
    browser           LowCardinality(String),
    referer           String CODEC(ZSTD(3)),
    accept_language   LowCardinality(String),

    is_bot            UInt8,
    bot_reason        LowCardinality(String),

    ingested_at       DateTime('UTC') DEFAULT now() CODEC(Delta, ZSTD(1)),

    -- "All clicks of contact X" (contact timeline, GDPR export/erasure) skips
    -- granules instead of scanning the whole account.
    INDEX idx_contact contact_id TYPE bloom_filter(0.01) GRANULARITY 4
)
-- Redeliveries carry the same event_id, merges keep one row (latest ingested_at).
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMM(received_at)
-- Every query is scoped to one account, then a date range and/or a message.
ORDER BY (account_id, toDate(received_at), message_id, event_id)
TTL toDateTime(received_at) + INTERVAL 25 MONTH DELETE;

-- Daily aggregate for dashboards: a few rows per (account, day, message).
CREATE TABLE clicks_daily
(
    account_id      UInt64,
    day             Date,
    message_id      UInt64,
    channel         LowCardinality(String),
    is_bot          UInt8,
    clicks          AggregateFunction(count),
    unique_contacts AggregateFunction(uniq, UInt64)
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(day)
ORDER BY (account_id, day, message_id, channel, is_bot)
TTL day + INTERVAL 5 YEAR DELETE;

CREATE MATERIALIZED VIEW clicks_daily_mv TO clicks_daily AS
SELECT account_id,
       toDate(received_at)   AS day,
       message_id,
       channel,
       is_bot,
       countState()          AS clicks,
       uniqState(contact_id) AS unique_contacts
FROM clicks
GROUP BY account_id, day, message_id, channel, is_bot;
