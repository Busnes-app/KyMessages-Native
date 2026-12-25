package migrations

// Migration 90 counts, per UTC day, the calls and the pairs of people whose direct link never
// worked: whether this server needs a call server. Nothing says who, where or which organization.
const blockedCallsSchema = `
CREATE TABLE blocked_calls (
 day VARCHAR(10) PRIMARY KEY,
 calls BIGINT NOT NULL,
 pairs BIGINT NOT NULL
);
`
