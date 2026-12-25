Changed

- **Web: when a session only ran out, signing in again goes on where you were.** The browser then keeps its encryption keys and search index instead of starting as a new device: on a hosted server for up to 30 days, on your own server until you sign out. They are deleted when something ended the session (a sign-out, "Revoke sessions", a new password, two-step sign-in or another role), and when another person signs in to Chat in the same browser. If the browser cannot delete them, Chat says so and does not open until it could. To tell the two apart, the session cookie stays in the browser for 30 days after the session; it opens nothing by then, `/api/auth/me` only answers how the session ended. Migration 93 adds three columns.
- **Two-step sign-in is turned on in one step.** The new session of the browser that turned it on and the end of all others are now saved together, so the recovery codes are always shown.
- **Expired sessions are cleared from the database once an hour.**
