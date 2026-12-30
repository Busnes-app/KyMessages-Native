package migrations

// Migration 94 adds the direct calls in which two people tried to connect to the daily count of
// blocked ones (migration 90). tried_blocked is how many of tried were blocked; blocked_calls.calls
// is higher on days when an older version, which knows no total and ignores both, counted too.
const directCallsSchema = `
ALTER TABLE blocked_calls ADD COLUMN tried BIGINT NOT NULL DEFAULT 0;
ALTER TABLE blocked_calls ADD COLUMN tried_blocked BIGINT NOT NULL DEFAULT 0;`
