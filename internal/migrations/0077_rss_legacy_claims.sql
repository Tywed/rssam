-- Legacy RSS URL identities are claimed once, independently of item hashes.
-- This table does not contribute to article and dedup activity statistics.
CREATE TABLE rss_legacy_claims (
    feed_id bigint NOT NULL REFERENCES feeds(id) ON DELETE CASCADE,
    legacy_hash bytea NOT NULL,
    claimed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (feed_id, legacy_hash)
);
