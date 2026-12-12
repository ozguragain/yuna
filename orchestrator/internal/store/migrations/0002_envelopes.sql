CREATE TABLE envelopes (
    envelope_id TEXT PRIMARY KEY,
    source      TEXT NOT NULL CHECK (source IN ('slash', 'interactive')),
    received_at TEXT NOT NULL
);

CREATE INDEX envelopes_received_at ON envelopes (received_at);
