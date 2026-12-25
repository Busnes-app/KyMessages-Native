package migrations

// Migration 93. session_revocations.ended_by records whether an expired session ran out ("time"), was
// ended by an event such as a new password ("event"), by a pause of its org ("org"), or because the
// same browser got a new one ("renewed"). Only browsers are told. Empty: written by an older version,
// not known. sessions.sign_in names the sign-in behind a browser session, and prior_ended says that
// something had ended the session this browser held before it.
const sessionEndedBy = `
ALTER TABLE sessions ADD COLUMN sign_in VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN prior_ended INTEGER NOT NULL DEFAULT 0;
ALTER TABLE session_revocations ADD COLUMN ended_by VARCHAR(8) NOT NULL DEFAULT '';`
