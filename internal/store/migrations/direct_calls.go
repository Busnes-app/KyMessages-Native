package migrations

// Migration 94 adds the direct calls in which two people tried to connect to the daily count of
// blocked ones (migration 90). tried_blocked is how many of tried were blocked; blocked_calls.calls
// is higher on days when an older version, which knows no total, counted too. call_sessions.
// direct_counted keeps a running call from being counted twice (1 in tried, 2 also as blocked), also
// after another replica took it over; the end of the call clears it. Older versions ignore it all.
const directCallsSchema = `
ALTER TABLE call_sessions ADD COLUMN direct_counted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE blocked_calls ADD COLUMN tried BIGINT NOT NULL DEFAULT 0;
ALTER TABLE blocked_calls ADD COLUMN tried_blocked BIGINT NOT NULL DEFAULT 0;`
