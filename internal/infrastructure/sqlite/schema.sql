-- One event = one database file. Mirrors the run5 model subset defined in
-- docs/event-export-format.md. All *_ms columns are unix milliseconds.

CREATE TABLE IF NOT EXISTS events (
    id                    TEXT PRIMARY KEY,
    name                  TEXT NOT NULL,
    slug                  TEXT NOT NULL DEFAULT '',
    date                  TEXT NOT NULL DEFAULT '',
    timezone              TEXT NOT NULL DEFAULT '', -- IANA zone from the export; default for Feibot CSV import
    use_race_date_for_age INTEGER NOT NULL DEFAULT 0,
    age_reference_year INTEGER,
    age_rule_revision INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS laps (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL,
    slug        TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS races (
    id                              TEXT PRIMARY KEY,
    event_id                        TEXT NOT NULL REFERENCES events(id),
    name                            TEXT NOT NULL,
    date                            TEXT NOT NULL DEFAULT '',
    started_at_ms                   INTEGER,
    lap_id                          TEXT REFERENCES laps(id),
    format                          TEXT NOT NULL DEFAULT 'FixedDistance',
    time_limit_seconds              INTEGER,
    category_excludes_top_by_gender INTEGER NOT NULL DEFAULT 0,
    timing_basis TEXT NOT NULL DEFAULT 'legacy',
    shift_assigned_starts INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS categories (
    id     TEXT PRIMARY KEY,
    name   TEXT NOT NULL,
    min    INTEGER,
    max    INTEGER,
    gender TEXT
);

-- Which categories are attached to which race (run5's category_race pivot).
-- The catalog (categories) is event-global; this table is what scopes the
-- "available for assignment" set per distance. Without it, the attached set
-- could only be inferred from member.category_id, which cannot represent a
-- category attached to a race but not yet assigned to anyone. Local
-- attach/detach is journaled (entity "race_category") and syncs back to run5.
CREATE TABLE IF NOT EXISTS race_categories (
    race_id     TEXT NOT NULL REFERENCES races(id),
    category_id TEXT NOT NULL REFERENCES categories(id),
    PRIMARY KEY (race_id, category_id)
);

CREATE INDEX IF NOT EXISTS idx_race_categories_race ON race_categories(race_id);

CREATE TABLE IF NOT EXISTS checkpoints (
    id                       TEXT PRIMARY KEY,
    event_id                 TEXT NOT NULL REFERENCES events(id),
    race_id                  TEXT NOT NULL REFERENCES races(id),
    name                     TEXT NOT NULL DEFAULT '',
    type                     INTEGER NOT NULL,
    sort                     INTEGER NOT NULL DEFAULT 0,
    board                    TEXT NOT NULL,
    since_ms                 INTEGER,
    since_offset_seconds     INTEGER,
    sleep_after_prev_seconds INTEGER,
    until_ms INTEGER,
    until_offset_seconds INTEGER,
    read_selection TEXT NOT NULL DEFAULT 'first'
);

CREATE INDEX IF NOT EXISTS idx_checkpoints_race_board ON checkpoints(race_id, board, sort);

CREATE TABLE IF NOT EXISTS members (
    id             TEXT PRIMARY KEY,
    event_id       TEXT NOT NULL REFERENCES events(id),
    race_id        TEXT NOT NULL REFERENCES races(id),
    category_id    TEXT REFERENCES categories(id),
    category_assignment_source TEXT,
    number         INTEGER,
    epc            TEXT,
    rfid           TEXT,
    first_name     TEXT NOT NULL DEFAULT '',
    last_name      TEXT NOT NULL DEFAULT '',
    gender         TEXT,
    dob            TEXT,
    city           TEXT,
    team           TEXT,
    status         INTEGER NOT NULL DEFAULT 0,
    start_time_ms  INTEGER,
    chip_start_time_ms INTEGER,
    chip_start_source TEXT NOT NULL DEFAULT '',
    chip_start_observation_id TEXT,
    start_time_source TEXT NOT NULL DEFAULT 'unknown',
    start_observation_id TEXT,
    finish_time_ms INTEGER,
    clean_time     TEXT
);

CREATE INDEX IF NOT EXISTS idx_members_event_epc ON members(event_id, epc);
CREATE INDEX IF NOT EXISTS idx_members_event_number ON members(event_id, number);
CREATE INDEX IF NOT EXISTS idx_members_race ON members(race_id);

CREATE TABLE IF NOT EXISTS rfid_logs (
    id                  TEXT PRIMARY KEY, -- md5(board+epc+timeMs+ant), see architecture.md
    event_id            TEXT NOT NULL REFERENCES events(id),
    status              INTEGER NOT NULL DEFAULT 0,
    number              INTEGER NOT NULL DEFAULT 0,
    time_ms             INTEGER NOT NULL,
    ant                 INTEGER NOT NULL DEFAULT 0,
    epc                 TEXT NOT NULL DEFAULT '',
    rssi                INTEGER NOT NULL DEFAULT 0,
    board               TEXT NOT NULL,
    disabled_at         INTEGER,
    observation_version INTEGER,
    capture_source_id   TEXT,
    origin_system       TEXT,
    origin_instance_id  TEXT,
    origin_sequence     INTEGER,
    edge_version        INTEGER,
    source_session_id   TEXT,
    identity_profile    TEXT,
    clock_evidence_id   TEXT,
    clock_quality       TEXT
);

CREATE INDEX IF NOT EXISTS idx_rfid_logs_time ON rfid_logs(event_id, time_ms);
CREATE INDEX IF NOT EXISTS idx_rfid_logs_board ON rfid_logs(board);
CREATE INDEX IF NOT EXISTS idx_rfid_logs_edge_physical ON rfid_logs(event_id, board, time_ms, ant);

-- Durable ownership boundary for push-own synchronization. A row is created
-- in the same event transaction as a locally accepted observation. Site
-- imports use the ordinary rfid_logs upsert and never enter this journal.
CREATE TABLE IF NOT EXISTS observation_outbox (
    origin_sequence INTEGER PRIMARY KEY,
    observation_id  TEXT NOT NULL UNIQUE REFERENCES rfid_logs(id),
    state           TEXT NOT NULL DEFAULT 'pending'
                    CHECK (state IN ('pending', 'sent', 'acked', 'rejected')),
    batch_id        TEXT,
    created_at      INTEGER NOT NULL,
    last_attempt_at INTEGER,
    attempt_count   INTEGER NOT NULL DEFAULT 0,
    acked_at        INTEGER,
    rejection       TEXT
);

CREATE INDEX IF NOT EXISTS idx_observation_outbox_state_sequence
    ON observation_outbox(state, origin_sequence);

-- Explicit local provisioning; never inferred from the event currently open.
-- Absence means ordinary trusted-LAN Feibot input. Explicit configuration,
-- including an empty revoked list, persists across restart and upgrades.
CREATE TABLE IF NOT EXISTS edge_input_policy (
    event_id TEXT PRIMARY KEY REFERENCES events(id),
    explicit_only INTEGER NOT NULL CHECK (explicit_only IN (0, 1))
);

CREATE TABLE IF NOT EXISTS edge_bindings (
    event_id TEXT NOT NULL REFERENCES events(id),
    board TEXT NOT NULL,
    source_session_id TEXT NOT NULL,
    PRIMARY KEY (event_id, board)
);

-- Locally received edge observations retain producer identity in their original
-- owned-wire envelope. They must not enter the legacy desk-owned v3 batch.
-- Imported or already-known observations do not acquire a relay journal row.
CREATE TABLE IF NOT EXISTS edge_observation_outbox (
    sequence INTEGER PRIMARY KEY AUTOINCREMENT,
    observation_id TEXT NOT NULL UNIQUE REFERENCES rfid_logs(id),
    event_id TEXT NOT NULL REFERENCES events(id),
    payload_json TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sent', 'acked', 'rejected')),
    created_at INTEGER NOT NULL,
    acked_at INTEGER,
    rejection TEXT,
    relay_endpoint TEXT,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    last_attempt_at INTEGER,
    lease_token TEXT,
    lease_until INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_edge_outbox_event_state
    ON edge_observation_outbox(event_id, state, sequence);

CREATE TABLE IF NOT EXISTS edge_relay_config (
    event_id TEXT PRIMARY KEY REFERENCES events(id),
    endpoint TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
    revision INTEGER NOT NULL,
    tls_bundle TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS results (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id      TEXT NOT NULL REFERENCES events(id),
    race_id       TEXT NOT NULL REFERENCES races(id),
    member_id     TEXT NOT NULL REFERENCES members(id),
    checkpoint_id TEXT REFERENCES checkpoints(id), -- NULL → manual judge entry
    rfid_log_id   TEXT REFERENCES rfid_logs(id),   -- NULL → manual judge entry
    time_ms       INTEGER NOT NULL,
    number        INTEGER
);

-- One derived result per rfid log (multiple NULLs allowed for manual results).
CREATE UNIQUE INDEX IF NOT EXISTS uq_results_rfid_log ON results(rfid_log_id);
CREATE INDEX IF NOT EXISTS idx_results_member_time ON results(member_id, race_id, time_ms);

-- Journal of local (offline) edits. Local edits win over re-imports: after an
-- event export is applied, the journal is replayed on top. It is also the
-- to-sync list for pushing offline changes back to the site (v0.3) and the
-- judge's audit trail. Values are JSON-encoded (null | number | string).
CREATE TABLE IF NOT EXISTS local_changes (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    entity     TEXT NOT NULL, -- race | checkpoint | member | rfid_log
    entity_id  TEXT NOT NULL,
    field      TEXT NOT NULL,
    old_value  TEXT NOT NULL,
    new_value  TEXT NOT NULL,
    changed_at INTEGER NOT NULL -- unix ms
);

CREATE INDEX IF NOT EXISTS idx_local_changes_entity ON local_changes(entity, entity_id);

-- Packet issuance is an independent registration journal. It deliberately
-- does not reuse local_changes (legacy overwrite sync) or the timing outboxes.
-- The full projection preserves string bibs/EPCs and person provenance that
-- cannot be reconstructed losslessly from the legacy members table.
CREATE TABLE IF NOT EXISTS packet_issuance_scopes (
    event_id     TEXT PRIMARY KEY REFERENCES events(id),
    scope_id     TEXT NOT NULL UNIQUE,
    baseline_id  TEXT NOT NULL,
    source_kind  TEXT NOT NULL CHECK (source_kind IN ('site')),
    installed_at INTEGER NOT NULL,
    site_feed_cursor TEXT NOT NULL DEFAULT '0'
);

CREATE TABLE IF NOT EXISTS packet_issuance_registrations (
    registration_id TEXT PRIMARY KEY REFERENCES members(id),
    event_id         TEXT NOT NULL REFERENCES events(id),
    value_json       TEXT NOT NULL,
    heads_json       TEXT NOT NULL DEFAULT '[]',
    deleted          INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_packet_issuance_registrations_event
    ON packet_issuance_registrations(event_id, registration_id);

CREATE TABLE IF NOT EXISTS packet_issuance_operations (
    operation_id       TEXT PRIMARY KEY,
    event_id           TEXT NOT NULL REFERENCES events(id),
    scope_id           TEXT NOT NULL,
    baseline_id        TEXT NOT NULL,
    origin_instance_id TEXT NOT NULL,
    origin_sequence    INTEGER NOT NULL,
    content_hash       TEXT NOT NULL,
    operation_json     TEXT NOT NULL,
    outcome            TEXT NOT NULL CHECK (outcome IN ('applied','equivalent','waiting_dependency','conflict','rejected')),
    outcome_code       TEXT,
    recorded_at        INTEGER NOT NULL,
    site_acknowledged  INTEGER NOT NULL DEFAULT 0,
    site_outcome       TEXT,
    site_outcome_code  TEXT,
    site_attempts      INTEGER NOT NULL DEFAULT 0,
    UNIQUE (origin_instance_id, origin_sequence)
);
CREATE INDEX IF NOT EXISTS idx_packet_issuance_operations_event
    ON packet_issuance_operations(event_id, recorded_at, operation_id);

CREATE TABLE IF NOT EXISTS packet_issuance_feed_heads (
    event_id                 TEXT PRIMARY KEY REFERENCES events(id),
    last_sequence            INTEGER NOT NULL DEFAULT 0,
    first_available_sequence INTEGER NOT NULL DEFAULT 1
);

CREATE TABLE IF NOT EXISTS packet_issuance_feed_actions (
    action_id           TEXT PRIMARY KEY,
    event_id            TEXT NOT NULL REFERENCES events(id),
    event_sequence      INTEGER NOT NULL,
    kind                TEXT NOT NULL CHECK (kind IN ('operation','server_change')),
    source_code         TEXT NOT NULL,
    source_operation_id TEXT,
    outcome             TEXT NOT NULL CHECK (outcome IN ('applied','equivalent','conflict')),
    outcome_code        TEXT,
    changes_json        TEXT NOT NULL,
    recorded_at         INTEGER NOT NULL,
    UNIQUE (event_id, event_sequence),
    UNIQUE (source_operation_id)
);
CREATE INDEX IF NOT EXISTS idx_packet_issuance_feed_event
    ON packet_issuance_feed_actions(event_id, event_sequence);

-- Live feed rows may be compacted only through the explicit bounded retention
-- path. The immutable private archive remains available for causal admission
-- and operator audit; clients behind the floor must rebase from bootstrap.
CREATE TABLE IF NOT EXISTS packet_issuance_feed_archives (
    action_id           TEXT PRIMARY KEY,
    event_id            TEXT NOT NULL REFERENCES events(id),
    event_sequence      INTEGER NOT NULL,
    kind                TEXT NOT NULL,
    source_code         TEXT NOT NULL,
    source_operation_id TEXT,
    outcome             TEXT NOT NULL,
    outcome_code        TEXT,
    changes_gzip        BLOB NOT NULL,
    recorded_at         INTEGER NOT NULL,
    archived_at         INTEGER NOT NULL,
    UNIQUE (event_id, event_sequence)
);
CREATE INDEX IF NOT EXISTS idx_packet_issuance_archive_event
    ON packet_issuance_feed_archives(event_id, event_sequence);

CREATE TABLE IF NOT EXISTS packet_issuance_site_feed_actions (
    action_id        TEXT PRIMARY KEY,
    event_id         TEXT NOT NULL REFERENCES events(id),
    site_sequence    TEXT NOT NULL,
    action_json      TEXT NOT NULL,
    application      TEXT NOT NULL CHECK (application IN ('applied','observed','review')),
    application_code TEXT,
    recorded_at      INTEGER NOT NULL,
    UNIQUE (event_id, site_sequence)
);
CREATE INDEX IF NOT EXISTS idx_packet_site_feed_event
    ON packet_issuance_site_feed_actions(event_id, recorded_at, action_id);

-- The current Desk projection may include pending local edits. Keep the last
-- authenticated site value separately so an expired feed cursor can be
-- rebased with a three-way merge instead of replacing local work.
CREATE TABLE IF NOT EXISTS packet_issuance_site_registrations (
    event_id         TEXT NOT NULL REFERENCES events(id),
    registration_id TEXT NOT NULL,
    value_json       TEXT NOT NULL,
    deleted          INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (event_id, registration_id)
);

-- Snapshot rebases are rare recovery boundaries. Retain the authenticated
-- snapshot and deterministic per-registration decisions for later review.
CREATE TABLE IF NOT EXISTS packet_issuance_snapshot_rebases (
    rebase_sequence    INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id           TEXT NOT NULL REFERENCES events(id),
    scope_id           TEXT NOT NULL,
    before_baseline_id TEXT NOT NULL,
    after_baseline_id  TEXT NOT NULL,
    before_cursor      TEXT NOT NULL,
    after_cursor       TEXT NOT NULL,
    snapshot_json      TEXT NOT NULL,
    applications_json  TEXT NOT NULL,
    recorded_at        INTEGER NOT NULL,
    UNIQUE (event_id, rebase_sequence)
);
CREATE INDEX IF NOT EXISTS idx_packet_snapshot_rebases_event
    ON packet_issuance_snapshot_rebases(event_id, rebase_sequence);

CREATE TABLE IF NOT EXISTS packet_issuance_resolutions (
    resolution_operation_id TEXT PRIMARY KEY REFERENCES packet_issuance_operations(operation_id),
    event_id                TEXT NOT NULL REFERENCES events(id),
    input_operation_id      TEXT NOT NULL UNIQUE REFERENCES packet_issuance_operations(operation_id),
    keep_input              INTEGER NOT NULL,
    reason                  TEXT NOT NULL,
    recorded_at             INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_packet_issuance_resolutions_event
    ON packet_issuance_resolutions(event_id, recorded_at, resolution_operation_id);

-- «Зафиксировать время»: wall-clock finishes the judge captured before a
-- participant number is known. They persist here so a restart doesn't lose
-- them (the bug: they used to live only in frontend state). Binding a number
-- turns one into a manual result via the existing manual-finish path (which is
-- journaled and synced) and the capture row is deleted. Unbound captures have
-- no run5 representation, so they are intentionally local-only (not journaled).
CREATE TABLE IF NOT EXISTS pending_captures (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id   TEXT NOT NULL REFERENCES events(id),
    time_ms    INTEGER NOT NULL,
    created_at INTEGER NOT NULL -- unix ms
);

-- Finish photos pulled from Chrono Cam phones over the LAN (read-only metadata,
-- orthogonal to the timing path). A judge matches them to a fixed time to confirm
-- a number without chasing the runner. See docs and the phone's live API.
-- photo_sources: registered phones to poll, keyed by the base URL the operator
-- enters; source_id/camera_label/skew are learned from the phone's GET /event.
CREATE TABLE IF NOT EXISTS photo_sources (
    base_url     TEXT PRIMARY KEY,
    event_id     TEXT NOT NULL REFERENCES events(id),
    source_id    TEXT NOT NULL DEFAULT '', -- stable phone id (learned)
    camera_label TEXT NOT NULL DEFAULT '',
    skew_ms      INTEGER NOT NULL DEFAULT 0, -- deskNow - phoneServerTime at last poll
    last_seen_at INTEGER,                     -- unix ms of last successful poll
    enabled      INTEGER NOT NULL DEFAULT 1
);

CREATE INDEX IF NOT EXISTS idx_photo_sources_event ON photo_sources(event_id);

-- photos: one row per finish track pulled from a phone. id = source_id+':'+track
-- id (idempotent). time_ms is the finish time corrected to the desk clock by the
-- source's measured skew, so it is directly comparable to rfid_logs/results times.
CREATE TABLE IF NOT EXISTS photos (
    id             TEXT PRIMARY KEY,
    event_id       TEXT NOT NULL REFERENCES events(id),
    source_id      TEXT NOT NULL DEFAULT '',
    camera_label   TEXT NOT NULL DEFAULT '',
    time_ms        INTEGER NOT NULL,            -- skew-corrected finish time (unix ms)
    bib            TEXT NOT NULL DEFAULT '',
    bib_source     TEXT NOT NULL DEFAULT 'none', -- manual | ocr | none
    status         INTEGER NOT NULL DEFAULT 0,   -- 0 raw, 1 reviewed, 2 approved (reserved)
    best_photo_url TEXT NOT NULL DEFAULT '',     -- absolute URL on the phone
    frames_json    TEXT NOT NULL DEFAULT '[]',   -- [{timestamp_epoch_ms,url}], absolute
    fetched_at     INTEGER NOT NULL              -- unix ms when pulled
);

CREATE INDEX IF NOT EXISTS idx_photos_event_time ON photos(event_id, time_ms);
CREATE INDEX IF NOT EXISTS idx_photos_event_bib ON photos(event_id, bib);

-- Per-event sync target for pushing/pulling to the run5 site (v0.3). One row
-- (the event's own id). The token authorizes the run5 sync endpoint; it never
-- leaves the desktop except in the X-SYNC-TOKEN header.
CREATE TABLE IF NOT EXISTS sync_config (
    event_id          TEXT PRIMARY KEY,
    base_url          TEXT NOT NULL DEFAULT '',
    token             TEXT NOT NULL DEFAULT '',
    last_synced_at    INTEGER, -- unix ms of last successful push
    last_payload_hash TEXT,    -- sha256 of last pushed payload (skip no-op re-push)
    pull_cursor       TEXT,    -- opaque RUN5 event change-feed cursor
    last_pulled_at    INTEGER, -- unix ms of last atomically applied feed page
    projection_pending INTEGER NOT NULL DEFAULT 0 -- committed feed input not yet projection-acked
);

-- O(1) shadow evidence for the replay planner. Versioned triggers are created
-- by migrate() after legacy columns have been added, so old databases never
-- fail while applying the embedded schema.
CREATE TABLE IF NOT EXISTS projection_revisions (
    event_id        TEXT PRIMARY KEY,
    config_revision INTEGER NOT NULL DEFAULT 0,
    input_revision  INTEGER NOT NULL DEFAULT 0
);

-- Durable acceptance evidence for the exact-hash/revision dual-read rollout.
-- This is telemetry, not projection input, and therefore has no revision trigger.
CREATE TABLE IF NOT EXISTS projection_evidence_parity (
    event_id                  TEXT PRIMARY KEY,
    revision_version          TEXT NOT NULL,
    checks                    INTEGER NOT NULL DEFAULT 0,
    matches                   INTEGER NOT NULL DEFAULT 0,
    mismatches                INTEGER NOT NULL DEFAULT 0,
    hash_only_mismatches      INTEGER NOT NULL DEFAULT 0,
    revision_only_mismatches  INTEGER NOT NULL DEFAULT 0,
    version_mismatches        INTEGER NOT NULL DEFAULT 0,
    last_checked_at_ms        INTEGER NOT NULL,
    last_mismatch_at_ms       INTEGER
);

-- Versioned field-acceptance evidence. The legacy event-only table above is
-- retained read-only so existing databases are upgraded additively without
-- misattributing historical counters to a newer contract or application build.
CREATE TABLE IF NOT EXISTS projection_evidence_acceptance (
    event_id                       TEXT NOT NULL,
    revision_version               TEXT NOT NULL,
    acceptance_window              TEXT NOT NULL,
    app_build                      TEXT NOT NULL,
    attempts                       INTEGER NOT NULL DEFAULT 0,
    checks                         INTEGER NOT NULL DEFAULT 0,
    matches                        INTEGER NOT NULL DEFAULT 0,
    mismatches                     INTEGER NOT NULL DEFAULT 0,
    hash_only_mismatches           INTEGER NOT NULL DEFAULT 0,
    revision_only_mismatches       INTEGER NOT NULL DEFAULT 0,
    version_mismatches             INTEGER NOT NULL DEFAULT 0,
    replay_failures                INTEGER NOT NULL DEFAULT 0,
    failed_mismatch_attempts       INTEGER NOT NULL DEFAULT 0,
    last_attempt_at_ms             INTEGER NOT NULL DEFAULT 0,
    last_checked_at_ms             INTEGER NOT NULL DEFAULT 0,
    last_mismatch_at_ms            INTEGER,
    last_failure_at_ms             INTEGER,
    last_failure_class             TEXT NOT NULL DEFAULT '',
    last_failure_exact_changed     INTEGER NOT NULL DEFAULT 0,
    last_failure_revision_changed  INTEGER NOT NULL DEFAULT 0,
    last_failure_version_mismatch  INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (event_id, revision_version, acceptance_window, app_build)
);

CREATE TABLE IF NOT EXISTS packet_issuance_reserve_origins (
    event_id TEXT PRIMARY KEY REFERENCES events(id),
    origins_json TEXT NOT NULL
);

-- Local derived photo-view cache token. Meaningful metadata changes invalidate
-- merge/count views atomically with the photo write; poll freshness and frame
-- growth alone do not. Visible burst frames are always read from the same view.
CREATE TABLE IF NOT EXISTS photo_metadata_revisions (
    event_id TEXT PRIMARY KEY,
    revision INTEGER NOT NULL DEFAULT 0
);

CREATE TRIGGER IF NOT EXISTS photo_metadata_insert_v1 AFTER INSERT ON photos
BEGIN
    INSERT INTO photo_metadata_revisions(event_id,revision) VALUES(NEW.event_id,1)
    ON CONFLICT(event_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS photo_metadata_delete_v1 AFTER DELETE ON photos
BEGIN
    INSERT INTO photo_metadata_revisions(event_id,revision) VALUES(OLD.event_id,1)
    ON CONFLICT(event_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS photo_metadata_update_v1 AFTER UPDATE ON photos
WHEN OLD.id IS NOT NEW.id OR OLD.event_id IS NOT NEW.event_id
 OR OLD.source_id IS NOT NEW.source_id OR OLD.camera_label IS NOT NEW.camera_label
 OR OLD.time_ms IS NOT NEW.time_ms OR OLD.bib IS NOT NEW.bib
 OR OLD.bib_source IS NOT NEW.bib_source OR OLD.best_photo_url IS NOT NEW.best_photo_url
BEGIN
    INSERT INTO photo_metadata_revisions(event_id,revision) VALUES(OLD.event_id,1)
    ON CONFLICT(event_id) DO UPDATE SET revision=revision+1;
    INSERT INTO photo_metadata_revisions(event_id,revision)
    SELECT NEW.event_id,1 WHERE NEW.event_id IS NOT OLD.event_id
    ON CONFLICT(event_id) DO UPDATE SET revision=revision+1;
END;
