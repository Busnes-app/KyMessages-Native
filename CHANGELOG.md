# Changelog

## Unreleased

- The container image is distroless (`gcr.io/distroless/static-debian12`) instead of Alpine:
  no shell, `apk` or `wget`, so `docker exec … sh` no longer works; run
  `/app/kymessages <command>` directly. The image has a `HEALTHCHECK`,
  `/app/kymessages healthcheck`, which asks `/api/settings` where the server listens. Use the same command in
  any Compose or orchestrator health check that called `wget` or `curl` inside the container,
  and change it together with the image, never before: an older image does not know the
  subcommand. The uid (10001), paths, volumes, ports and environment are unchanged, and existing
  data opens as before. arm64 images now cross-compile instead of building under emulation.
- Refresh the vendored browser assets to ky-ui `0.13.0`. The shipped browser bundle is unchanged.
- Introduce the native KyMessages server with direct messages, channels, threaded
  replies, attachments, Web Push, voice and video calls, and guest meetings.
- Add KyIdentity sign-in and directory sync, SCIM provisioning, and an operator
  console for workspace settings, agents, audit logs, and backups.
- Support single-instance SQLite deployments with sealed KyRecovery backup
  capsules and an encrypted attachment mirror. See the [restore guide](docs/RESTORE.md).
- Publish native container images to `ghcr.io/busnes-app/kymessages` after the
  first release. Follow the [setup guide](README.md#container-image-and-docker-compose)
  for local previews and the [product definition](docs/PRODUCT.md) for encryption
  and hosted tenancy release gates.
