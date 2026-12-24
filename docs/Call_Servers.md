# Several call servers for a hosted cell

Multi-tenant mode only. A cell can have more than one LiveKit server, with **one active** and the
others standing by. Which one is active is kept in the database and changed by commands, while
KyMessages runs. With one server, and in single mode, `KY_LIVEKIT_URL` works as before
([Reverse_Proxy_Networking.md](Reverse_Proxy_Networking.md)).

## Configuration

`KY_CALL_SERVERS_FILE` names a JSON file, the same on every replica. It replaces
`KY_LIVEKIT_URL`; both together stop the start.

```json
{
  "servers": [
    {"id": "a", "url": "wss://calls-a.example.com", "admin_url": "https://calls-a-admin.example.com:8443", "key_file": "/run/secrets/calls-a.key"},
    {"id": "b", "url": "wss://calls-b.example.com", "admin_url": "https://calls-b-admin.example.com:8443", "key_file": "/run/secrets/calls-b.key"}
  ],
  "test_secret_file": "/run/secrets/calls-test.secret"
}
```

- `id`: up to 32 lower-case letters, digits and hyphens. The database names a server by it, so an
  ID never moves to another machine.
- `url`: where people's apps connect. The page's security policy allows every server in the file.
- `admin_url`: where KyMessages opens and ends rooms. It must not be public.
- `key_file`: one line `key: secret`, as in LiveKit's own key file, with at least 32 bytes of secret.
  Every server has its own key and secret, so a ticket for one is worth nothing at another.
- `test_secret_file`: the secret (at least 32 bytes) of the monitor that makes the test calls.

LiveKit runs with `room: {auto_create: false}`: KyMessages opens each room itself.

## States

`kymessages call-server status` shows the active server, its state, the **generation**, the last
passed test call, and for each server its calls, people and rooms still to be ended. A line "without a
call server (from KY_LIVEKIT_URL)" counts what dates from before the file: no command and no server of
the file ends those rooms, and they hold up the same things as a lost server's (below). So before a cell
changes over to the file, run `status` with the file while KyMessages still runs with `KY_LIVEKIT_URL`, and
wait until that line is gone.

Go back from the file to `KY_LIVEKIT_URL` only when `status` shows no rooms still to be ended for any server of
the file. The one server would be asked about the others' rooms too, and its "not found" would count as their end.

| State | Meaning |
|---|---|
| `closed` | Nobody gets in. Calls that need a call server read "Calls are interrupted. Please try again shortly." Direct calls go on. |
| `testing` | Only test calls. |
| `open` | People get in. |

The generation rises by one with every command that applies. Every command names the one it
follows (`--from`), so a late command is refused and a repeated one changes nothing. Each applied
command leaves one audit entry (`call.server_close`, `call.server_prepare`, `call.server_open`).

## Switching to another server

1. `kymessages call-server close a --from 7`. Calls on `a` end; people see it and can join again. This
   works also when `a` is no longer in the file.
2. **Power `a` off** and make sure that nothing can reach it. A ticket lasts 15 minutes, and people
   already connected stay connected as long as the server runs.
3. `kymessages call-server prepare b --fenced a --from 8`. It asks for the ID `a` once more: from
   here on every room on `a` counts as gone.
4. Make a test call (below).
5. `kymessages call-server open b --from 9`, within 10 minutes of the test call.

`a` may start again as a standby server 15 minutes after step 1, empty.

**Restarting the active server** goes the same way: `close a`, **wait 15 seconds**, restart LiveKit,
`prepare a --restarted`, test call, `open a`. The wait lets a room that was just being opened land on
the server before its restart, not after it. **The very first server** needs neither: `prepare a --from 0`,
test call, `open a --from 1`.

If a command's answer is lost, run `status` and repeat the same command.

While a server is lost and not yet fenced, whatever needs proof that one of its rooms has ended
stays pending: removing a person from a call (503 `call_retirement_pending`), closing a meeting,
deleting an organization. Step 3
finishes them.

## Test calls

The monitor sends its secret as `Authorization: Bearer …`:

- `POST /api/call-servers/test` answers `{"server","generation","url","tickets"}`: the active server and
  two tickets for a room of its own, a new one for every test. While `closed` it answers 409
  `call_server_closed`, and 502 `call_server_unreachable` when the server doesn't answer.
- `POST /api/call-servers/test/passed` with `{"generation": 9}`, once sound and picture arrived both ways,
  answers 204. It counts only for the current generation. A failed test is not reported.

## After a database restore

`kymessages invalidate-grants` ([RESTORE.md](RESTORE.md)) closes the active server: the backup can
name a server that is no longer the active one. Before opening one again, restart LiveKit on
**every** server that may still run calls, then `prepare … --restarted` for the server that
`status` shows (or `--fenced` for another one), test call, `open`.
