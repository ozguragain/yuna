CREATE TABLE envelopes_new (
    envelope_id TEXT PRIMARY KEY,
    source      TEXT NOT NULL CHECK (source IN ('slash', 'interactive', 'events_api')),
    received_at TEXT NOT NULL
);

INSERT INTO envelopes_new (envelope_id, source, received_at)
SELECT envelope_id, source, received_at FROM envelopes;

DROP TABLE envelopes;
ALTER TABLE envelopes_new RENAME TO envelopes;
CREATE INDEX envelopes_received_at ON envelopes (received_at);

ALTER TABLE requests ADD COLUMN channel_id TEXT NOT NULL DEFAULT '';
ALTER TABLE requests ADD COLUMN thread_ts TEXT NOT NULL DEFAULT '';
ALTER TABLE requests ADD COLUMN source_surface TEXT NOT NULL DEFAULT 'slash_query'
    CHECK (source_surface IN ('slash_query', 'mention'));
ALTER TABLE requests ADD COLUMN actor_role TEXT NOT NULL DEFAULT 'member'
    CHECK (length(actor_role) > 0);
ALTER TABLE requests ADD COLUMN pii_masked_count INTEGER NOT NULL DEFAULT 0
    CHECK (pii_masked_count >= 0);

CREATE TABLE published_reports (
    id              INTEGER PRIMARY KEY,
    request_id      TEXT NOT NULL REFERENCES requests(id),
    channel_id      TEXT NOT NULL,
    root_thread_ts  TEXT NOT NULL,
    message_ts      TEXT NOT NULL UNIQUE,
    slack_user      TEXT NOT NULL,
    actor_role      TEXT NOT NULL DEFAULT 'member' CHECK (length(actor_role) > 0),
    question        TEXT NOT NULL,
    sql             TEXT NOT NULL,
    explanation     TEXT NOT NULL DEFAULT '',
    columns_json    TEXT NOT NULL CHECK (json_valid(columns_json)),
    tables_json     TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(tables_json)),
    row_count       INTEGER NOT NULL CHECK (row_count >= 0),
    truncated       INTEGER NOT NULL DEFAULT 0 CHECK (truncated IN (0, 1)),
    created_at      TEXT NOT NULL
);

CREATE INDEX published_reports_thread_lookup
    ON published_reports(channel_id, root_thread_ts, id DESC);
