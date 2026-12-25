# KyMessages repository

KyMessages is a native team chat, voice/video calling, and operator console server built on the
Ky suite server base. It ships channels, DMs, attachments, Web Push, native bot/agent accounts,
optional LiveKit SFU / WebRTC calls and KyCalendar guest meetings, KyIdentity SSO/directory sync,
SCIM 2.0, and encrypted KyRecovery backup capsules.

- `kymessages` is the binary and local image name; `KY_APP_NAME` defaults to
  `KyMessages` and is the capsule identity only, never a display name. `internal/config.AppVersion` is shared by CLI and capsule paths.
  Preserve explicit legacy service names for existing pairing pins/capsules.
- Compose binds to loopback by default. Build `kymessages:local` with the build overlay until
  the first native release. Base Compose and the release workflow use the owner-approved
  `ghcr.io/busnes-app/kymessages` package (`KY_IMAGE` pins a verified digest). The retired
  Matrix images use `kymessage-server`. The app never runs as root: the image's `USER` is 10001 (owning
  its own `/app/data` and `/app/backups`, copied in with `--chown` from a builder stage). The runtime
  image is distroless static (no shell, `apk` or `wget`) and runs no external program; a new one
  needs a static build copied in, pinned by digest. Its `HEALTHCHECK` (and any Compose or probe check)
  runs `/app/kymessages healthcheck`, a GET of `/api/settings` at `KY_HOST:KY_PORT` (loopback for a wildcard host: 127.0.0.1, then ::1 when it is `::` and 127.0.0.1 refuses). Builder stages run on
  `$BUILDPLATFORM` and cross-compile for `$TARGETARCH`. Compose runs it as `KY_UID:KY_GID` (required, the
  owner of `./data` and `./backups`) with `cap_drop: [ALL]`, `no-new-privileges`,
  `read_only: true` and a `/tmp` tmpfs; `scripts/check-compose-proxy.sh` fails if any of that is lost.
  Dockerfile base images are pinned by tag and digest (Dependabot's `docker` entry bumps them). Preserve existing overlay chains. The release target is SQLite, one instance. Single mode is a hard one-instance-per-database constraint: each process holds the `single_instance` job lease (`cmd/server/single_instance.go`) and a second start against the same database is refused (startup waits up to 32 s for a crashed holder's lease to lapse). A process that loses the lease refuses call operations at once and exits non-zero (`instanceLease.Held`/`Lost`).
- A PR's changelog entry is its own file in `changelog.d/` (see its README), never an edit of `CHANGELOG.md`.
- `make clean` removes generated artifacts only; never runtime data or backups.
- `cmd/server` `bootstrapAdmin` creates the local admin on an empty database as
  `KY_ADMIN_USERNAME` (default `admin`, passed through by Compose); when `KY_ADMIN_PASSWORD` is
  blank, it atomically writes a generated one-time password to
  `<KY_DATA_DIR>/initial-admin-password` (`0600`) and logs only the file path (never the password
  or username). A failed user count stops
  startup rather than reading as empty. `init-admin` reads the password from stdin (no echo on
  a terminal) and has no `-password` flag: argv is world-readable. A KyIdentity user whose
  username another account in use holds is refused, never merged: a webhook create gets 409 with
  sync reason `username_conflict` (recovery: rename, then Resync Directory in KyIdentity), an
  update keeps the old username and applies the rest, both audit `sso.sync_conflict` with opaque
  IDs (never usernames); sign-in gets 409 with `sso.login_conflict`.

- Read [docs/PRODUCT.md](docs/PRODUCT.md) before product scope changes; it is the product
  definition: what ships, what is later or out of scope, and known risks. Keep it
  in step when a shipped capability or approved decision changes.
- Root owns product definition and cross-domain documentation in `docs/`; children
  own the runtime domains indexed below. Keep product plans distinct from shipped
  capabilities and verify claims against code before publishing them.

# DOX framework

- DOX is highly performant AGENTS.md hierarchy installed here
- Agent must follow DOX instructions across any edits

## Core Contract

- AGENTS.md files are binding work contracts for their subtrees
- Work products, source materials, instructions, records, assets, and durable docs must stay understandable from the nearest applicable AGENTS.md plus every parent AGENTS.md above it

## Read Before Editing

1. Read the root AGENTS.md
2. Identify every file or folder you expect to touch
3. Walk from the repository root to each target path
4. Read every AGENTS.md found along each route
5. If a parent AGENTS.md lists a child AGENTS.md whose scope contains the path, read that child and continue from there
6. Use the nearest AGENTS.md as the local contract and parent docs for repo-wide rules
7. If docs conflict, the closer doc controls local work details, but no child doc may weaken DOX

Do not rely on memory. Re-read the applicable DOX chain in the current session before editing.

## Update After Editing

Every meaningful change requires a DOX pass before the task is done.

- Keep this root file under 16 KB; put new detail in the child doc that owns it.

Update the closest owning AGENTS.md when a change affects:

- purpose, scope, ownership, or responsibilities
- durable structure, contracts, workflows, or operating rules
- required inputs, outputs, permissions, constraints, side effects, or artifacts
- user preferences about behavior, communication, process, organization, or quality
- AGENTS.md creation, deletion, move, rename, or index contents

Update parent docs when parent-level structure, ownership, workflow, or child index changes. Update child docs when parent changes alter local rules. Remove stale or contradictory text immediately. Small edits that do not change behavior or contracts may leave docs unchanged, but the DOX pass still must happen.

## Hierarchy

- Root AGENTS.md is the DOX rail: project-wide instructions, global preferences, durable workflow rules, and the top-level Child DOX Index
- Child AGENTS.md files own domain-specific instructions and their own Child DOX Index
- Each parent explains what its direct children cover and what stays owned by the parent
- The closer a doc is to the work, the more specific and practical it must be

## Child Doc Shape

- Create a child AGENTS.md when a folder becomes a durable boundary with its own purpose, rules, responsibilities, workflow, materials, or quality standards
- Work Guidance must reflect the current standards of the project or user instructions; if there are no specific standards or instructions yet, leave it empty
- Verification must reflect an existing check; if no verification framework exists yet, leave it empty and update it when one exists

Default section order:
- Purpose
- Ownership
- Local Contracts
- Work Guidance
- Verification
- Child DOX Index

## Style

- Keep docs concise, current, and operational
- Document stable contracts, not diary entries
- Put broad rules in parent docs and concrete details in child docs
- Prefer direct bullets with explicit names
- Do not duplicate rules across many files unless each scope needs a local version
- Delete stale notes instead of explaining history
- Trim obvious statements, repeated rules, misplaced detail, and warnings for risks that no longer exist

## Closeout

1. Re-check changed paths against the DOX chain
2. Update nearest owning docs and any affected parents or children
3. Refresh every affected Child DOX Index
4. Remove stale or contradictory text
5. Run existing verification when relevant
6. Report any docs intentionally left unchanged and why


## Child DOX Index

- `docs/agents/root-contracts.md` - moved root instruction sections; read before editing the corresponding product or operations area.
