CREATE TABLE requests (
    id            TEXT PRIMARY KEY,
    slack_user    TEXT NOT NULL,
    question      TEXT NOT NULL,
    status        TEXT NOT NULL CHECK (status IN (
                      'GENERATING',
                      'PENDING_APPROVAL',
                      'EXECUTING',
                      'DONE',
                      'REJECTED',
                      'EXPIRED',
                      'FAILED'
                  )),
    artifact_json TEXT CHECK (artifact_json IS NULL OR json_valid(artifact_json)),
    tool          TEXT NOT NULL DEFAULT 'postgres.query' CHECK (length(tool) > 0),
    args_hash     TEXT CHECK (args_hash IS NULL OR length(args_hash) > 0),
    attempt       INTEGER NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    created_at    TEXT NOT NULL,
    expires_at    TEXT,
    decided_at    TEXT,

    CHECK (
        (artifact_json IS NULL AND args_hash IS NULL)
        OR (artifact_json IS NOT NULL AND args_hash IS NOT NULL)
    ),
    CHECK (
        status NOT IN ('PENDING_APPROVAL', 'EXECUTING')
        OR (artifact_json IS NOT NULL AND args_hash IS NOT NULL)
    ),
    CHECK (status <> 'PENDING_APPROVAL' OR expires_at IS NOT NULL),
    CHECK (
        status NOT IN ('DONE', 'REJECTED', 'EXPIRED', 'FAILED')
        OR decided_at IS NOT NULL
    ),
    CHECK (
        status IN ('DONE', 'REJECTED', 'EXPIRED', 'FAILED')
        OR decided_at IS NULL
    )
);

CREATE INDEX requests_pending_expiry ON requests(status, expires_at);

CREATE TABLE audit (
    id           INTEGER PRIMARY KEY,
    request_id   TEXT NOT NULL,
    slack_user   TEXT NOT NULL,
    question     TEXT NOT NULL,
    kind         TEXT NOT NULL CHECK (kind IN ('approval', 'execution')),
    tool         TEXT NOT NULL CHECK (length(tool) > 0),
    args_hash    TEXT NOT NULL CHECK (length(args_hash) > 0),
    sql          TEXT,
    attempt      INTEGER NOT NULL CHECK (attempt >= 0),
    verdict      TEXT NOT NULL CHECK (verdict IN ('approved', 'rejected', 'expired')),
    duration_ms  INTEGER CHECK (duration_ms IS NULL OR duration_ms >= 0),
    row_count    INTEGER CHECK (row_count IS NULL OR row_count >= 0),
    truncated    INTEGER NOT NULL DEFAULT 0 CHECK (truncated IN (0, 1)),
    error        TEXT,
    created_at   TEXT NOT NULL
);

CREATE INDEX audit_request ON audit(request_id, id);
CREATE UNIQUE INDEX audit_execution ON audit(request_id, attempt) WHERE kind = 'execution';
CREATE INDEX audit_created ON audit(created_at);

CREATE TRIGGER audit_no_update
BEFORE UPDATE ON audit
BEGIN
    SELECT RAISE(ABORT, 'audit is append-only');
END;

CREATE TRIGGER audit_no_delete
BEFORE DELETE ON audit
BEGIN
    SELECT RAISE(ABORT, 'audit is append-only');
END;
