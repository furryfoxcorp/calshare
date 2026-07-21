-- Two-phase user deletion. Add deactivation/purge-timer columns to users, and
-- give the four users(id) foreign keys that had no action a real ON DELETE so a
-- purge can succeed. SQLite cannot alter a foreign key in place, so each of the
-- four child tables is recreated with the same columns and indexes and its data
-- copied over. None of these four tables is referenced by any other table, so
-- the drop-and-rename is safe with foreign_keys enabled.

ALTER TABLE users ADD COLUMN deactivated_at TEXT;
ALTER TABLE users ADD COLUMN purge_after TEXT;

-- attendee_state.local_user_id -> SET NULL
CREATE TABLE attendee_state_new (
  id              INTEGER PRIMARY KEY,
  object_id       INTEGER NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
  attendee_email  TEXT NOT NULL,
  cn              TEXT,
  role            TEXT,
  partstat        TEXT NOT NULL DEFAULT 'NEEDS-ACTION',
  rsvp            INTEGER NOT NULL DEFAULT 1,
  is_local_user   INTEGER NOT NULL DEFAULT 0,
  local_user_id   INTEGER REFERENCES users(id) ON DELETE SET NULL,
  schedule_status TEXT,
  last_updated_at TEXT NOT NULL,
  last_reply_sequence INTEGER NOT NULL DEFAULT -1,
  last_reply_dtstamp TEXT NOT NULL DEFAULT '',
  UNIQUE (object_id, attendee_email)
);
INSERT INTO attendee_state_new SELECT * FROM attendee_state;
DROP TABLE attendee_state;
ALTER TABLE attendee_state_new RENAME TO attendee_state;
CREATE INDEX attendee_state_email ON attendee_state (attendee_email);

-- schedule_inbox_objects.origin_user_id -> SET NULL
CREATE TABLE schedule_inbox_objects_new (
  id              INTEGER PRIMARY KEY,
  user_id         INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  href            TEXT NOT NULL,
  etag            TEXT NOT NULL,
  ical_blob       BLOB NOT NULL,
  itip_method     TEXT NOT NULL CHECK (itip_method IN ('REQUEST','REPLY','CANCEL','COUNTER','REFRESH')),
  uid             TEXT NOT NULL,
  origin_user_id  INTEGER REFERENCES users(id) ON DELETE SET NULL,
  origin_email    TEXT,
  created_at      TEXT NOT NULL,
  UNIQUE (user_id, href)
);
INSERT INTO schedule_inbox_objects_new SELECT * FROM schedule_inbox_objects;
DROP TABLE schedule_inbox_objects;
ALTER TABLE schedule_inbox_objects_new RENAME TO schedule_inbox_objects;
CREATE INDEX schedule_inbox_user ON schedule_inbox_objects (user_id);

-- imip_outbound_queue.from_user_id -> CASCADE
CREATE TABLE imip_outbound_queue_new (
  id              INTEGER PRIMARY KEY,
  object_id       INTEGER REFERENCES objects(id) ON DELETE SET NULL,
  from_user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  to_address      TEXT NOT NULL,
  itip_method     TEXT NOT NULL,
  message_id      TEXT NOT NULL UNIQUE,
  in_reply_to     TEXT,
  uid             TEXT NOT NULL,
  body_blob       BLOB NOT NULL,
  status          TEXT NOT NULL CHECK (status IN ('pending','sending','sent','failed_retry','failed_final')),
  attempt_count   INTEGER NOT NULL DEFAULT 0,
  next_attempt_at TEXT,
  last_error      TEXT,
  created_at      TEXT NOT NULL,
  sent_at         TEXT
);
INSERT INTO imip_outbound_queue_new SELECT * FROM imip_outbound_queue;
DROP TABLE imip_outbound_queue;
ALTER TABLE imip_outbound_queue_new RENAME TO imip_outbound_queue;
CREATE INDEX imip_outbound_pending ON imip_outbound_queue (status, next_attempt_at);

-- audit_events.actor_user_id -> SET NULL
CREATE TABLE audit_events_new (
  id            INTEGER PRIMARY KEY,
  ts            TEXT NOT NULL,
  actor_user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
  actor_kind    TEXT NOT NULL,
  event         TEXT NOT NULL,
  target_kind   TEXT,
  target_id     INTEGER,
  metadata_json TEXT,
  client_ip     TEXT
);
INSERT INTO audit_events_new SELECT * FROM audit_events;
DROP TABLE audit_events;
ALTER TABLE audit_events_new RENAME TO audit_events;
CREATE INDEX audit_events_ts ON audit_events (ts);
