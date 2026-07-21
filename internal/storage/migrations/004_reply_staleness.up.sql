-- Track the SEQUENCE and DTSTAMP of the last applied iTIP REPLY per attendee so
-- stale replies can be rejected (RFC 5546 3.2.3: ignore a REPLY whose SEQUENCE
-- is older than recorded; for equal SEQUENCE the latest DTSTAMP wins).
-- last_reply_sequence defaults to -1 so the first reply (SEQUENCE 0, or absent)
-- always applies.
ALTER TABLE attendee_state ADD COLUMN last_reply_sequence INTEGER NOT NULL DEFAULT -1;
ALTER TABLE attendee_state ADD COLUMN last_reply_dtstamp TEXT NOT NULL DEFAULT '';
