package migrations

// Migration 93 records whether an expired session ran out ("time"), was ended by an event such as a
// new password ("event") or by a pause of its org ("org"). Only browsers are told. Empty: written by
// an older version, not known.
const sessionEndedBy = `ALTER TABLE session_revocations ADD COLUMN ended_by VARCHAR(8) NOT NULL DEFAULT '';`
