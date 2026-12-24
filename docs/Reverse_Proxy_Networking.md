# Reverse proxy and media networking

How to place a reverse proxy in front of Native KyMessages so the server sees each visitor's real
IP address, carries WebSocket chat/signaling traffic reliably, and optionally routes LiveKit SFU
media for larger group calls. Applies to `docker-compose.proxy.yml`.

## Why the proxy shares the app's network

Login and IP-keyed lockouts, plus audit log client addresses, depend on the direct peer address
being the real caller. Traffic that crosses between Docker networks or loops through a published
host port is source-NATed to a bridge gateway (`10.x.0.1`) shared by every visitor — causing one
attacker's failed logins to lock out everyone.

Instead, the reverse proxy joins `kymessages-net` and reaches the container by name
(`http://kymessages:8080`). Container-to-container traffic ignores published ports, and the proxy
overlay publishes none.

Each Ky app keeps its own Docker network (`kypost-net`, `kymessages-net`, etc.) so apps cannot
reach one another; only the reverse proxy joins multiple app networks.

## Setup

1. Append `docker-compose.proxy.yml` to `COMPOSE_FILE` in `.env`, keeping existing overlays
   (build, LAN-DNS, static-IP). Never replace the chain with `-f`.
2. Set `KY_APP_URL=https://<your host>`, `KY_SESSION_SECRET`, and
   `KY_TRUSTED_PROXIES=<proxy address>/32` (the proxy's pinned IP on `kymessages-net`).
   - Generate `KY_SESSION_SECRET` once with `openssl rand -hex 32` and keep it stable across
     restarts.
   - An `http://` `KY_APP_URL` is refused in production mode (`KY_ENV=production`).
   - `KY_TRUSTED_PROXIES` must list the proxy's exact `/32` address — never the subnet, which
     includes the Docker gateway and other containers that could then forge `X-Forwarded-For`.
3. Bring KyMessages up first so it creates and owns `kymessages-net` (`10.91.0.0/24` by default;
   override with `KY_NETWORK` / `KY_NETWORK_SUBNET`).

### With the static-IP overlay

`docker-compose.static-ip.yml` uses the same `KY_NETWORK_SUBNET`. Pin KyMessages and the proxy at
distinct addresses inside the subnet (for example, app at `10.91.0.20` and `cloudflared` or
`nginx` at `10.91.0.10`), and keep no unpinned containers on `kymessages-net`.

## cloudflared

Join an existing `cloudflared` container to `kymessages-net` as an external network:

```yaml
services:
  cloudflared:
    networks:
      kypost-net:
        ipv4_address: 10.89.0.10
      kymessages-net:
        ipv4_address: 10.91.0.10
networks:
  kypost-net:
    external: true
  kymessages-net:
    external: true
```

Route a single HTTPS hostname to KyMessages — the native server handles the web app, REST API,
WebSocket chat/signaling (`/api/v1/ws`), external guest meeting rooms (`/api/meet/{token}` and
`/api/meet/{token}/ws`), OIDC callbacks (`/api/sso/*`), directory sync webhooks, and operator
console (`/console`) all on port `8080`:

```yaml
ingress:
  - hostname: chat.example.com
    service: http://kymessages:8080
  - service: http_status:404
```

Set `KY_TRUSTED_PROXIES=10.91.0.10/32` and recreate KyMessages.

## nginx

Ensure WebSocket upgrades (`Upgrade` / `Connection`) and long read timeouts are enabled so
`/api/v1/ws` and `/api/meet/{token}/ws` stay connected, and set `client_max_body_size` at or above
`KY_MAX_UPLOAD_BYTES` (default 25 MiB) for chat attachments:

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

server {
    listen 443 ssl http2;
    server_name chat.example.com;
    # ssl_certificate, ssl_certificate_key ...

    client_max_body_size 32m;

    location / {
        proxy_pass http://kymessages:8080;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 1h;
        proxy_send_timeout 1h;
    }
}
```

Run `nginx` on `kymessages-net` at a pinned IP and put that `/32` in `KY_TRUSTED_PROXIES`.

## Voice, video & optional LiveKit SFU

KyMessages supports two calling modes with zero extra subdomains required for basic P2P calls:

1. **Direct P2P WebRTC (default, zero extra services):**
   - Signaling runs over the existing `/api/v1/ws` (and `/api/meet/{token}/ws` for guests)
     WebSocket connection through your normal HTTPS reverse proxy.
   - To connect directly, each browser asks a STUN server for its public address, so that server
     sees the address. The default is Google's public server, `stun:stun.l.google.com:19302`
     (none in multi-tenant mode). Set `KY_STUN_URLS` (comma-separated `stun:`/`stuns:` URIs) to
     use your own, or `KY_STUN_URLS=none` to ask none: direct calls then connect only where the
     browsers reach each other without one, for example in the same network.
   - Every browser sends its media to each of the others, so in multi-tenant mode such a call takes
     4 people while anyone's camera or shared screen is on, or 6 with voice only
     (`KY_CALL_DIRECT_MAX_VIDEO`, `KY_CALL_DIRECT_MAX_VOICE`). One more is told that the call is
     full, or keeps the camera off. Someone who loses the connection keeps their place for a
     minute; a server restart forgets kept places. A page or app from before these rules can't
     join a multi-tenant call: it is told to reload or update (409 `call_app_outdated`).
2. **Optional LiveKit SFU (`KY_LIVEKIT_URL`, `KY_LIVEKIT_API_KEY`, `KY_LIVEKIT_API_SECRET`):**
   - Enables multi-party SFU routing and automatic escalation from P2P calls.
   - A hosted cell can have several servers with one active: [Call_Servers.md](Call_Servers.md).
   - Proxy LiveKit's signaling port (`http://livekit:7880`) over HTTPS/WSS on a dedicated hostname
     (e.g. `https://sfu.example.com`), blocking `/twirp/` externally (`return 404;`) so LiveKit's
     admin RPC API stays internal only:

     ```nginx
     server {
         listen 443 ssl;
         server_name sfu.example.com;
         # ssl_certificate, ssl_certificate_key ...
         location ^~ /twirp/ { return 404; }
         location / {
             proxy_pass http://livekit:7880;
             proxy_http_version 1.1;
             proxy_set_header Upgrade $http_upgrade;
             proxy_set_header Connection $connection_upgrade;
             proxy_read_timeout 1h;
         }
     }
     ```

   - LiveKit gives browsers its own STUN list; `KY_STUN_URLS` covers direct calls only. Without
     `rtc.stun_servers`, `rtc.turn_servers` or its embedded TURN server on UDP (`turn.udp_port`),
     LiveKit names public ones. Set one of them in LiveKit's configuration to avoid that.
   - Run LiveKit with `room: {auto_create: false}`. KyMessages creates each room before it issues a
     token, and retires the room when the call's guest seat or the outside-guest switch goes away. With
     auto-create on, a guest's cached 15-minute token would bring a deleted room back.
   - With several organizations: when LiveKit can't be reached for about six and a half minutes, calls
     that use it can end (those of an organization with call media still waiting to be cleaned up).
     People rejoin when it is back. Direct calls go on.
   - Forward direct media ports (`TCP 7881` and `UDP 7882`) to the LiveKit host. HTTP tunnels such
     as `cloudflared` cannot carry WebRTC UDP media; restrictive client firewalls require an
     external TURN/TLS relay on TCP 443 / UDP 3478 with a DNS-only hostname and trusted
     certificate.
   - **Changing or removing the LiveKit server (single instance).** Each call room is recorded
     with the server that issued it, and only that server can confirm the room is gone. Removing
     someone from a call deletes its room, so their saved join token stops working. Plan the
     change:
     1. **End running calls before upgrading**, then upgrade KyMessages with `KY_LIVEKIT_URL`
        unchanged and start it once. Rooms the older version recorded don't name their server.
        The configured server retires any it still has at once. A room it doesn't have (its call
        ended before the restart) stays queued: "not found" from one server proves nothing about
        a room that may be on another. Calls ended before the upgrade leave none, and
        peer-to-peer calls never do; otherwise expect about one per LiveKit call that was
        running at the upgrade.
        - Such a room does not hold up the start, new calls in its chat room, or removing anyone
          else. It keeps only the person removed from that call blocked from that chat room's
          calls (and a removal of someone who held a token for it reports pending).
        - It is tried again after 1 minute, then after a pause that doubles each time up to
          24 hours, across restarts. A server that confirms it deleted the room clears it.
        - Each start logs one warning with the count and the command below, never room names.
        - Once every LiveKit server this install used before the configured one is shut down for
          good (if it never used another, that already holds), **stop KyMessages** and run
          `kymessages forget-call-server -unrecorded` to count them, then
          `kymessages forget-call-server -unrecorded -earlier-servers-shut-down -confirm` to drop
          them. This works whichever server is configured.
     2. End the calls on the old server before switching: leave them or wait until nobody is in
        one.
     3. Change or remove `KY_LIVEKIT_URL` and restart. Rooms the old server still holds stay
        queued, and the server starts with a warning that counts them. Until they are retired,
        removing someone from one of those calls answers 503 `call_retirement_pending`: the
        person is removed, but their old token may still work. The removed person also cannot
        join that room's calls again.
     4. To retire those rooms, point `KY_LIVEKIT_URL` at the old server again for one start. If
        that server is shut down for good, **stop KyMessages** and run
        `kymessages forget-call-server -url <old URL>` instead.
        - It refuses while KyMessages runs, because it needs the database's single-instance lease
          (and checks it again in the transaction that drops the rooms).
        - It refuses the server KyMessages last started with, so start it once with the new
          setting first.
        - It shows how many rooms and people it affects. Run it again with `-confirm` to drop the
          queued rooms, which is recorded in the audit log (`call.server_forgotten`).
        - Only do this for a server that can no longer accept any token.
     - A server is recognised by its address: the scheme (ws and http are one, wss and https
       another), host and port of `KY_LIVEKIT_URL`, without any path. Two URLs for one server
       that differ there (another host name for it, say) count as two servers, and one host
       serving two LiveKit servers under different paths counts as one.
   - **Going back to an older KyMessages after this upgrade** means restoring the backup taken
     before it: an older build refuses to start on a database a newer one migrated (as after
     every migration), and queued call rooms recorded since are lost with that restore.
   - **A crash between a removal and its room's deletion** leaves the old room reachable until
     KyMessages starts again: the removal is already queued, and every start retires queued rooms
     on the configured server before it serves.

## Outbound Web Push connectivity

When Web Push is enabled (default; disable with `KY_PUSH_ENABLED=false`), the KyMessages server
opens outbound HTTPS connections (port 443) to browser push endpoints (FCM, Mozilla AutoPush,
Apple Web Push). Ensure your egress firewall allows outbound TCP 443 from the `kymessages`
container. The server validates every registered push endpoint against private/loopback IP ranges
to prevent SSRF.

## Verify

Sign in as an operator and open **Settings > Network path** (or `GET /api/installer/network`).
All five checks should report **Pass**:

- Request arrived through a trusted proxy (direct peer is in `KY_TRUSTED_PROXIES`)
- Proxy reports HTTPS (`X-Forwarded-Proto: https`)
- `KY_APP_URL` uses `https://`
- Request `Host` matches `KY_APP_URL`
- `KY_TRUSTED_PROXIES` names explicit `/32` addresses (not empty, not a broad subnet)

Your real client IP address — not the proxy's `10.91.0.x` IP — must be shown.

## Recovering Docker network conflicts

- `network kymessages-net declared as external, but could not be found`: start KyMessages first,
  then start the reverse proxy.
- `network kymessages-net was found but has incorrect label`: remove the manually created network
  so Compose can recreate it cleanly:

  ```sh
  docker compose down
  docker network inspect kymessages-net -f '{{range .Containers}}{{.Name}} {{end}}'
  docker network disconnect -f kymessages-net <container>
  docker network rm kymessages-net
  ```


## Gated hosted call affinity

`KY_TENANCY_MODE=multi` is still refused at startup. The following describes the runtime
contract for internal qualification, not an authorized hosted deployment or an alternative to
S3. Single-mode proxy configuration stays unchanged.

Route all `/api/v1/rooms/{room}/calls/…` requests by the **same room ID**, including member
state/join/leave/escalate/WebSocket and guest `calls/guest/{token}/…` paths. Hashing the whole
URL, cookie, guest token or client IP splits call control. Ordinary `/api/v1/ws` and
`/api/meet/{token}/ws` carry chat/lobby traffic and may reach any replica. Keep the same
eligible call replicas and consistent hash policy on every edge. One Nginx illustration:

```nginx
# http context; example backend names only, not a deployment manifest
map $uri $ky_call_room {
    ~^/api/v1/rooms/([^/]+)/calls/ $1;
    default "";
}
map $http_upgrade $ky_call_connection {
    default upgrade;
    "" close;
}
upstream ky_room_calls {
    hash $ky_call_room consistent;
    server messages-a:8080;
    server messages-b:8080;
}
# Inside the existing HTTPS server, retaining its trusted-proxy/TLS policy:
location ~ ^/api/v1/rooms/[^/]+/calls/ {
    proxy_pass http://ky_room_calls;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $ky_call_connection;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_read_timeout 75s;
}
```

The application authorizes the exact principal/org/room before claiming ownership. A request
on a competing replica returns 503 `call_owner_unavailable` with `Retry-After: 1`; it neither
redirects credentials to a pod address nor creates another call. Correct inconsistent edge
routing instead of retrying a different unverified host. After a dead owner stops renewing,
its lease expires within 90 seconds; a new owner retires old media before issuing fresh
credentials and clients rejoin through the same room route. Media can be interrupted.

Keep the eligible call pool stable while calls are active. For a topology change, drain and
stop removed owners' call processing before changing the eligible pool; a still-running old
owner would otherwise keep renewing its lease. Do not claim seamless rolling migration or
hosted capacity from this example. PostgreSQL/S3, isolation, browser/media, recovery and all
other launch gates remain required. Guest E2EE is not established by room affinity.


For experimental multi-mode upgrades through migration 65, stop the old processes first.
Shared guest admissions created before exact invite binding cannot be trusted after an
invitation changes, so guests must knock and be admitted again. The upgrade retires known
old guest media targets and preserves human session grants; single-mode guest sessions keep
their existing in-memory behavior. This is not a hosted rolling-upgrade procedure.

The same holds for the upgrade through migration 90 (limits for direct calls): stop every old
instance before the first new one starts. An old instance knows neither the limits nor the
version an app states when it joins, so side by side the answer would depend on the instance.
Running calls end with the old instances; open pages must be reloaded before the next call.
