# Changelog

## [v0.25.5] - 2027-01-01

### Breaking

- Backup cleanup no longer limits deletions per run.

## [v0.25.4] - 2027-01-01

### Added

- `PATCH /api/v1/admin/platform-stack/incidents/read` lets admins mark
  selected or all platform stack incidents as read, including suppressed
  incidents. Admins share the read status. User sessions are unaffected.
- The Alertmanager webhook accepts `VTAFarmCPUThrottled` alerts as
  `cpu_throttled` incidents. For these incidents, `usage_percent` reports
  the percentage of CPU scheduling periods throttled over the last 24 hours.

## [v0.25.3] - 2026-12-29

### Fixed

- Toggling public REST access and running `migrate-private-vta` now work
  whether or not the VTA REST root URL in the DID document ends with a
  single slash. Rollback preserves the original URL.

## [v0.25.2] - 2026-12-28

### Breaking

- The chart now creates a CronJob, ServiceAccount, Role and RoleBinding
  in `longhorn-system` by default. Upgrades need permission to create those
  resources. Set `backupCleanup.enabled=false` to skip them.

### Added

- `GET /api/v1/monitor/storage` reports Longhorn volume health for
  UptimeRobot. Send `MONITOR_TOKEN` as a bearer token. The endpoint returns
  HTTP 503 for faulted volumes, degradation lasting at least five minutes
  or unavailable health data.
- The backup cleanup job checks for orphaned tenant backups daily at
  04:00 UTC. It only reports proposed changes unless you set
  `backupCleanup.dryRun=false`. The default retention period is 30 days
  from marking an orphan, with a limit of 10 deletions per run.

### Changed

- Updated the Trust Tasks Go SDK, its specs and the Gin CORS middleware.

## [v0.25.1] - 2026-12-23

### Added

- `PUT /api/v1/setup/{id}/public-rest` lets owners of running, Farm-hosted
  VTA-only agents disable public REST access even without Full Stack Access.
  Enabling it requires Full Stack Access. New agents still start private.
- Changes briefly restart the agent. Disabling access removes the public
  route but leaves the URL in the signed DID history. Owners must wait ten
  minutes before enabling access again.
- Poll `public_rest` in `GET /api/v1/setup/{id}` to track progress. Session
  lists and details omit `url` during a change and after a failed attempt.
  If the change fails, the endpoint may still be public. Retry the change
  and check the session again.
- Migration 000058 stores the change status and the earliest time owners
  can re-enable access.

### Changed

- `migrate-private-vta --list` and `--all` now skip sessions whose owners
  have Full Stack Access. Use `--session-id` to target one of those sessions
  explicitly.

### Fixed

- The Docker build now uses Go 1.27.5. This fixes a `go mod download`
  failure after the Kubernetes dependencies began requiring Go 1.27.

## [v0.25.0] - 2026-12-13

### Breaking

- New VTA-only agents, including pool and load test agents, have no public
  hostname or Ingress. REST listens on loopback for health checks. Clients
  must reach the agent by DID through its mediator. Full Stack and existing
  VTA-only agents keep their public endpoints.
- For new VTA-only sessions, `POST /api/v1/setup` returns `setup_pending`
  and omits `url`. Clients must also handle `dns_provisioned` on older
  sessions and an absent `url` in session details.

### Added

- `POST /api/v1/setup/validate?mode=vta_only` skips Cloudflare checks.
  Omitting `mode` still validates Full Stack DNS.
- Operators can use [`migrate-private-vta`][migration] to preview, migrate
  or roll back eligible legacy sessions while preserving the agent's DID
  and volume. Migration is opt-in. Both migration and rollback interrupt
  the agent.

[migration]: https://github.com/ic3software/vtafarm-api/blob/v0.25.0/docs/migrate-private-vta.md

## [v0.24.1] - 2026-12-10

### Added

- Session owners can resume or cancel their own upgrade batches through
  the session API.
- Storage incidents retain the first reported usage percentage and storage
  readings so clients can show disk usage at the time of the alert.

### Fixed

- Session metrics now include available filesystem space in historical
  series and live summaries.

## [v0.24.0] - 2026-12-10

### Added

- Administrators can inspect and expand existing session component volumes
  to supported sizes up to 2 GiB. The API restarts the affected workload
  if the filesystem needs a remount and waits for the requested capacity.
  The Helm chart grants the API permission to patch persistent volume claims.
- The admin resource usage endpoint reports seven-day CPU and memory peaks
  and 95th percentiles, plus current storage usage, per session and component.
- Batch resource updates accept `keep_memory_limits` to preserve the live
  memory limit for selected components while applying other resource changes.

## [v0.23.5] - 2026-12-08

### Breaking

- Cluster DNS sync now requires `CLUSTER_INGRESS_IP` to be the ingress load
  balancer's public IPv4 address. If the value is missing or invalid, the API
  reports a sync error and keeps the existing DNS rules.

### Fixed

- Pods using cluster DNS now reach Full Stack mediator and VTC hostnames at
  the public ingress IP. This lets VTAs resolve VTC room DIDs with the
  public-only address policy and verify TLS against the original hostname.

### Added

- Cluster DNS also registers the VTA and DID hosting hostnames of running
  Full Stack sessions and the VTA hostname of running VTA-only sessions.
  `preview-internal-dns` shows the ingress IP for each registered hostname.

## [v0.23.4] - 2026-12-07

### Added

- The API updates CoreDNS rules every minute to route mediator and VTC
  hostnames for running Full Stack sessions through Traefik inside the cluster.
  The Helm chart grants the API access to read and update the existing
  `vtafarm-internal-dns` ConfigMap in `kube-system`.
- The API's read-only `preview-internal-dns` command lists the expected DNS
  route for each matching service in running Full Stack sessions.

### Changed

- Public Platform Stack status checks resolve hostnames through public DNS
  and connect to public IP addresses. In-cluster diagnostic probes use
  cluster DNS.

## [v0.23.3] - 2026-12-05

### Added

- Session owners and administrators can restart an individual service in a
  running session. The API waits for the replacement pod to become ready
  and rejects restart requests during an upgrade or rollback.

### Fixed

- VTAs activated from a pool can restart after another device is added.
  The activation check uses the original provisioning request.

## [v0.23.2] - 2026-12-03

### Added

- Administrators can filter tenant sessions by exact VTA name, retrieve a
  session's owner, configuration, and Trust Registry details, and stream
  setup logs for VTA-only sessions as well as Full Stack sessions.

### Changed

- New workloads use factory memory requests of 32 MiB for VTA, DID Hosting,
  and Trust Registry, with a 128 MiB limit for Trust Registry. The migration
  updates only defaults that still match the previous factory memory settings
  and preserves existing workloads.
- Updated the Trust Tasks libraries and Kubernetes Go dependencies.

### Fixed

- Public Platform Stack status checks retry once after a transport error and
  log the result of an in-cluster probe if the public check still fails.
- When Cloudflare denies DNS access during setup, the error message directs
  administrators to check the API token permissions and allowed IP addresses.

## [v0.23.1] - 2026-11-27

### Fixed

- Trust Registry setup uses one configured DID resolver throughout referral
  publication and retries when VTA readiness briefly precedes DIDComm
  connectivity.
- Reissuing a DID Hosting administrator enrollment after the original link is
  opened creates a unique subject for a separate passkey-only backup
  administrator instead of targeting the setup administrator again.

## [v0.23.0] - 2026-11-25

### Added

- Component resource profiles include CPU requests and limits for new
  deployments, upgrades, capacity planning, and administrator updates to
  existing sessions.
- Per-component PVC storage defaults control new deployments and capacity
  estimates without resizing existing PVCs.
- An authenticated Alertmanager webhook records tenant resource and
  availability incidents, with tenant-isolated history, filtering, read state,
  resolution tracking, and incident-window log downloads; incidents raised
  during upgrades remain available only to administrators.
- The Helm chart supports an optional existing Secret and token revision for
  Alertmanager webhook authentication.

## [v0.22.0] - 2026-11-23

### Added

- New and upgraded VTA-only and Full Stack deployments use dedicated
  readiness, liveness, and startup probes; rollbacks restore the health probe
  paths supported by the previous component images.

### Changed

- Updated Trust Tasks, proof, and Go networking dependencies.

## [v0.21.4] - 2026-11-20

### Fixed

- Retained-log exports fall back to live Kubernetes logs when a Loki query
  fails instead of failing the download.
- New Full Stack mediators request 200 MiB of persistent storage instead of
  1 GiB, and capacity estimates use the reduced footprint.

## [v0.21.3] - 2026-11-19

### Added

- Session log exports can read retained history from a configured Loki endpoint,
  enforce seven-day or 30-day access limits, and include the selected range in
  the archive manifest; exports fall back to live Kubernetes logs when Loki is
  not configured.
- The Helm chart exposes the Loki query endpoint and timeout used for retained
  log exports.

### Fixed

- New and upgraded VTA, DID Hosting, and VTC deployments omit the obsolete
  `MALLOC_ARENA_MAX` setting, which their jemalloc-based images do not use;
  image upgrades also remove it from existing deployments.

## [v0.21.2] - 2026-11-18

### Breaking

- Tenant metrics are disabled by default. Set `metrics.queryURL` explicitly to
  a Prometheus or Thanos Query endpoint to keep tenant metrics enabled on
  upgrades that relied on the previous default.

### Fixed

- Finalizing a VTA relocation keeps the relocated pod ready on its target node
  while removing temporary scheduling constraints, preventing Kubernetes from
  reactivating an older ReplicaSet.

## [v0.21.1] - 2026-11-16

### Changed

- Updated Trust Tasks, proof, and CORS dependencies.

### Fixed

- New and upgraded DID Hosting and VTC deployments cap glibc malloc arenas to
  reduce retained idle memory, matching the existing VTA tuning.
- Full Stack mediator setup reads and validates the administrator key from its
  owner-only profile instead of exposing the private key in Kubernetes logs.

## [v0.21.0] - 2026-11-16

### Added

- Session owners and administrators can query bounded historical metrics and
  live SSE updates for an entire stack, component, or pod, including CPU,
  memory, network, persistent storage, resource limits, and pod readiness.
- User profiles expose their metrics plan and retention entitlement: seven
  days for standard access and 30 days for Full Stack access.
- The administrator dashboard can use Prometheus for cluster usage, select a
  source explicitly, and fall back to Kubernetes metrics when necessary.
- The Helm chart configures the private Thanos query endpoint and bounded
  query, live-stream, cache, and concurrency settings.

### Fixed

- New and upgraded Full Stack mediators trust the mounted Vault CA instead of
  disabling TLS verification; upgrades also remove persisted insecure Vault
  options from existing mediator configuration.
- Session upgrade status returns an empty success response before the first
  upgrade instead of reporting the missing history as an error.

## [v0.20.1] - 2026-11-13

### Fixed

- New and upgraded VTA deployments cap glibc malloc arenas to reduce retained
  idle memory; an operator script can apply the same setting to existing
  deployments before their next image upgrade.
- Completed VTA relocations remove their one-shot scheduling gate and affinity
  so later upgrades, restarts, and replacements return to the default
  Kubernetes scheduler instead of creating automatic placement plans.

## [v0.20.0] - 2026-11-12

### Added

- Administrators can enable maintenance mode with a custom message only after
  active workflows finish, inspect operations that block the transition, and
  keep administrative maintenance work available while user mutations are
  paused.

### Changed

- Image defaults now track the images successfully deployed for all five
  Platform Stack components, and administrators can update multiple defaults
  atomically.
- Existing Platform Stack component images are backfilled as defaults without
  replacing previously configured values.

## [v0.19.3] - 2026-11-09

### Changed

- Updated Trust Tasks, CORS, Go synchronization, and toolchain dependencies.

### Fixed

- Provisioning plans can release placement-gated pods during an active upgrade
  or rollback, preventing the placement and upgrade workers from waiting on
  each other while relocations remain blocked.

## [v0.19.2] - 2026-11-09

### Fixed

- New VTA deployments use the default Kubernetes scheduler instead of the
  guarded relocation policy; reviewed relocations still apply placement gates
  and affinity one workload at a time.
- Placement plans complete immediately after their final task and reject
  cancellation when no queued work remains.

## [v0.19.1] - 2026-11-08

### Changed

- Recommended placement begins relocating VTA-only workloads when their source
  node enters the High memory band instead of waiting for the Hot threshold.
- Placement polling reuses one storage-free workload inventory, while the Admin
  overview loads storage details separately from compact Longhorn
  `BackupVolume` summaries.

### Fixed

- Placement worker memory no longer scales with the complete retained Longhorn
  backup history on every reconciliation poll.

## [v0.19.0] - 2026-11-08

### Added

- A leader-elected placement worker classifies node memory headroom, reserves
  capacity, and safely provisions or relocates VTA-only workloads while
  preserving their Kubernetes and Longhorn storage identity.
- Administrator placement APIs expose workload inventory, recommendations,
  reviewed plans, progress, retries, cancellation, and rollback.
- The Helm chart installs the placement worker with dedicated RBAC and supports
  disabled, canary, and enabled activation modes.

### Changed

- Placement inventory uses bounded cluster-wide Kubernetes and Longhorn reads
  instead of issuing several API calls for every VTA workload.

## [v0.18.3] - 2026-11-05

### Changed

- Administrator session listings accept page sizes of 20, 50, 100, or 500
  and omit the platform stack, which has its own administration surface.
- A successful platform VTA upgrade also makes that image the user-facing VTA
  default.

### Fixed

- Running sessions with missing resource settings import and cache their live
  deployment values so administrator listings report customizations correctly.
- Capacity estimates reserve the resource footprint of non-running pooled VTAs
  before calculating availability for either VTA-only or Full Stack sessions.

## [v0.18.2] - 2026-11-05

### Fixed

- Administrator setup-session listings return up to 20 results per page again
  instead of returning only one.

## [v0.18.1] - 2026-11-05

### Added

- Administrator session listings support case-insensitive search by session
  or VTC name, numeric session or user ID, owner email, or owner public ID,
  plus exact status filtering and matching-status discovery.
- Upgrade batch listings can return only the newest running or paused batch
  for lightweight portal status refreshes.

### Changed

- Administrator session pages load from one database snapshot, include owner
  details, and use cached desired resource settings without per-row Kubernetes
  requests.

### Fixed

- Deleting a user cascades to their upgrade batches and tasks so pooled-session
  cleanup is no longer blocked by the upgrade history foreign key.

## [v0.18.0] - 2026-11-04

### Added

- Pooled VTA claims prewarm the selected agent while confirmation is pending
  and activate that deployment directly after confirmation, avoiding a
  separate provisioning pod for faster handoff in both admin and public flows.
- Administrators can retry a claimed pooled VTA whose activation failed
  without repeating the claim or comparison-code confirmation.
- Pool batches retain their VTA image so inventory can be replenished after
  every existing member has been cleaned up.

### Changed

- Legacy empty pool batches are removed during migration because their VTA
  image cannot be recovered; new batches remain available for replenishment.
- Updated Trust Tasks, Go networking, and Kubernetes dependencies.

## [v0.17.1] - 2026-10-31

### Added

- Administrators can pin an immutable default image for each platform
  component through authenticated image-default endpoints.
- Component image lists identify the pinned default so user-facing clients can
  preselect it and fall back to the `latest` image when no valid pin exists.

## [v0.17.0] - 2026-10-30

### Added

- Proof-authenticated `auth/oob` Trust Tasks let an existing Keyring identity
  sign in through a short-lived QR or same-device request, a two-digit
  confirmation, explicit wallet approval, and a bounded browser session.
- Completed VTA claims and administrator grants create revocable Keyring login
  bindings; verified legacy claims are linked on first use, and users can list
  or revoke bindings together with their derived sessions.
- Farm DID documents advertise a validated `SignInPortal` service, and a new
  integration contract documents the Keyring sign-in protocol and outcomes.

### Changed

- The Helm chart configures the sign-in portal from the frontend host by
  default and supports a Farm display name for Keyring approval screens.
- The Keyring acquisition contract now covers both authenticated and public
  VTA claims and separates acquisition from the new sign-in flow.

## [v0.16.1] - 2026-10-28

### Changed

- Updated Trust Task protocol support for VTA authentication and errors, DID
  Hosting ACL management, and the related Go dependencies.

### Fixed

- Full Stack setup recovery includes an enabled Trust Registry and can resume
  failures from its final setup step.
- Trust Registry DID verification uses propagation-aware public DNS lookups so
  newly created records are not blocked by stale host-level DNS caches.

## [v0.16.0] - 2026-10-27

### Added

- Capability-token-protected public endpoints reserve, inspect, confirm, and
  reject claims from enabled public-signup VTA pools without requiring a Farm
  account.
- Administrators can create and pause public-signup pools, monitor public
  inventory states, and add capacity to an existing pool with idempotent
  admission and preparation.
- Startup recovery resumes interrupted pool preparation alongside sessions and
  upgrades.

### Changed

- Updated Trust Tasks Go dependencies.

### Fixed

- VTA DID logs are validated and stripped of merged command diagnostics before
  publication to DID Hosting.

## [v0.15.2] - 2026-10-25

### Breaking

- Removed the standalone `/api/v1/status/vta` endpoint; VTA availability is
  now included in `/api/v1/status/platform`.

### Added

- Public infrastructure status reports sanitized Database, Kubernetes, and
  Vault component states in one response.
- Public platform status reports sanitized VTA, Mediator, DID Hosting, and VTC
  component states while collecting concurrent failures without fail-fast
  cancellation.

## [v0.15.1] - 2026-10-25

### Added

- Public, rate-limited status endpoints report VTA Farm control-plane, VTA,
  and shared-platform availability without exposing dependency or
  infrastructure details.

### Changed

- Internal monitoring endpoints accept `MONITOR_TOKEN` through Authorization
  Bearer authentication so credentials do not need to appear in monitored
  URLs; query-token authentication remains temporarily available for cutover.

## [v0.15.0] - 2026-10-24

### Added

- Full Stack deployments can optionally provision a Trust Registry during
  creation or enable one later, with resumable setup, explicit failure states,
  and safe teardown behavior.
- Trust Registry provisioning creates its identity, grants setup access,
  publishes its referral through the VTA, configures the VTC, and verifies the
  resulting connection.
- Trust Registry images, resource defaults, capacity estimates, upgrades,
  exports, and recovery are supported alongside the existing Full Stack
  components.

## [v0.14.2] - 2026-10-21

### Changed

- Updated the Trust Tasks Go dependency.

### Fixed

- Legacy mobile connection reservations are settled during migration so they
  no longer prevent users from creating or refreshing QR codes.
- Failed Keyring administrator grants reach a final state, expose the failure
  reason, and allow users to generate a new QR code instead of repeatedly
  retrying the failed grant.

## [v0.14.1] - 2026-10-17

### Added

- Users and administrators can recover sessions that fail during component
  deployment by selecting replacement images and resuming from the failed
  stage. Recovery reconciles existing deployments while preserving PVC data
  and completed setup jobs.
- Full-stack recovery accepts image selections for VTA, Mediator, DID Hosting,
  and VTC; VTA-only recovery accepts the VTA image.

### Fixed

- Container image responses list `latest`, `nightly`, and `main` builds ahead
  of other available images.

## [v0.14.0] - 2026-10-15

### Added

- Administrators can create batches of pre-provisioned VTAs, reserve them for
  QR-based claims, confirm or reject claimants, retry failed preparation, and
  clean up unused inventory.
- Pooled VTAs prepare DNS, DID, storage, and Kubernetes resources in advance,
  then remain scaled to zero until a confirmed claim activates them.
- Container image responses identify `latest`, `nightly`, and `main` builds and
  include image creation times.

### Changed

- Cluster capacity estimates account for pooled inventory while distinguishing
  parked, zero-replica VTAs from active workloads.
- Updated Go networking, synchronization, and WebAuthn dependencies.

## [v0.13.1] - 2026-10-13

### Changed

- Clarified the mobile connection guide's endpoint construction, redeem
  correlation, hand-over recovery, and error handling.

### Fixed

- Pending VTA claim redemption replies emit `details.confirmBy` as UTC Unix
  seconds only while the claim is awaiting confirmation, matching the Trust
  Task schema.

## [v0.13.0] - 2026-10-13

### Breaking

- Removed the VTA Browser Plugin SIOP login and identity-linking endpoints and
  storage; passkeys remain the account authentication method.
- Replaced the legacy mobile-connection callback states with VTA Claim
  reservations, VTI trigger links, and explicit claim confirmation or
  rejection.

### Added

- A public `/trust-task/trust-tasks` endpoint accepts proof-authenticated,
  replay-protected `provision/vta/claim/0.1` and
  `provision/vta/redeem/0.1` Trust Tasks and returns signed responses.
- VTA Claim reservations support initial VTA provisioning and granting
  additional administrator access, with short-code verification before the
  claimant key is installed.
- Farm signing-key generation and configuration support the public Farm DID,
  Trust Task endpoint, and VTI trigger-link host.

### Fixed

- Deleting a session recursively removes all of its VTA secrets from Vault
  instead of leaving non-seed secrets behind.

## [v0.12.1] - 2026-10-05

### Changed

- Updated Go dependencies for Kubernetes, CORS handling, database migrations,
  the PostgreSQL driver, networking, and synchronization.

## [v0.12.0] - 2026-10-05

### Breaking

- `fullstack_access` replaces `beta_access`, and the admin endpoint moves to
  `/api/v1/admin/users/{id}/fullstack-access`.

### Added

- Users without Fullstack Access can hold at most two undeleted VTAs, including
  provisioning and failed sessions. Deletion frees a slot; concurrent creation
  cannot exceed the limit.
- User profiles include `vta_count` and `vta_limit` (null for unlimited access).

## [v0.11.1] - 2026-10-04

### Changed

- Farm-provisioned VTC communities enable single-admin mode, allowing the
  initial administrator to add another administrator without requiring a
  second existing approver.

## [v0.11.0] - 2026-09-30

### Added

- Automatic Mobile Connection APIs issue signed QR callbacks, accept mobile
  administrator DIDs, expose progress, and record app completion for initial
  setup and running VTAs.
- Migration 000039 adds durable mobile connection requests so accepted work can
  recover after retries or API restarts.
- Mobile app integration documentation includes the QR payload, request and
  response examples, and expected error handling.

### Changed

- Administrators connected through the automatic mobile flow use the
  `mobile integration` ACL label.
- Each environment supplies its own `MOBILE_CONNECTION_SIGNING_KEY`; VTA Farm
  derives callback URLs from the configured cluster domain.

## [v0.10.0] - 2026-09-30

### Added

- Admin endpoints to read and save persistent component memory defaults.
  Migration 000038 adds the resource defaults table.

### Changed

- New deployments and capacity estimates use the saved memory defaults.
  Saving defaults leaves existing deployments unchanged.
- Factory memory requests/limits are now 128Mi/256Mi for Mediator,
  64Mi/256Mi for VTC, 16Mi/64Mi for VTA, and 64Mi/128Mi for DID Hosting,
  totaling 272Mi/704Mi for a full stack.
- Admin memory edits require requests and limits between 16Mi and 1Gi,
  with requests no greater than limits. Rollback still supports older values.

### Fixed

- Session resource summaries read live deployments when stored settings are
  absent instead of displaying the latest defaults as existing allocations.

## [v0.9.4] - 2026-09-29

### Changed

- DID Hosting management uses signed Trust Tasks and verifies signed replies;
  the removed REST management and bearer-token flows are no longer supported.
- DID Hosting enrollment requires the claim code alongside the single-use URL.

## [v0.9.3] - 2026-09-29

### Changed

- New VTA, mediator and DID-hosting workloads request 64 MiB of memory with
  256 MiB limits; VTC workloads request 128 MiB with a 512 MiB limit.
- New VTA, DID-hosting and VTC workloads apply explicit Fjall cache, write
  buffer and journal budgets, including VTA-only sessions.
- Capacity estimates use the same resource profiles as workload provisioning.

## [v0.9.2] - 2026-09-29

### Added

- DID Hosting enrollment responses include the required claim code together
  with the single-use enrollment URL.

## [v0.9.1] - 2026-09-29

### Added

- Failed component image upgrades automatically restore the previous image,
  including recovery of interrupted rollbacks after an API restart.

### Fixed

- Full-stack setup grants the ephemeral VTC setup DID one-time handoff access,
  allowing VTC to replace it with its permanent admin DID.

## [v0.9.0] - 2026-09-27

### Added

- Admin resource endpoints expose desired and live memory settings and apply
  validated single-session or batch changes with sequential readiness checks
  and rollback on failure.

### Changed

- New VTA, VTC and DID-hosting workloads use safer memory defaults for their
  embedded Fjall stores, and capacity estimates account for the higher limits.

### Fixed

- Failed setup sessions retain the stage where they stopped, including
  compatibility inference for sessions created before this release.

## [v0.8.0] - 2026-09-27

### Breaking

- The share-code connection API has been removed, including
  `PUT /api/v1/setup/{id}/sharing`, its admin equivalent and
  `POST /api/v1/setup/connection/validate`. `MAX_STACK_CONNECTIONS` has also
  been removed and no longer has any effect. Clients must inspect and submit
  DID-hosting and mediator DIDs instead.

### Added

- `POST /api/v1/setup/connection/inspect` validates a DID-hosting DID and a
  separately selected mediator DID, then classifies the host as platform,
  in-farm or external. VTA-only creation accepts the same DID pair.
- External DID hosting retains the generated VTA `did.jsonl` for download and
  pauses at `awaiting_did_publication`. Owner-only download and validation
  endpoints resume setup after the published DID history resolves correctly.

### Changed

- In-farm custom connections identify their DID host directly instead of using
  an owner-generated share code.

## [v0.7.1] - 2026-09-24

### Fixed

- Configuration updates can create and remove the temporary Kubernetes Secrets
  used by write and rollback Jobs, so applying a change no longer fails before
  the Job starts.

## [v0.7.0] - 2026-09-23

### Added

- Session owners can read, validate and update the TOML configuration of each
  component in a running agent; admins can do the same for the platform stack.
  VTA-only agents expose only their VTA configuration.
- Applying a change restarts only the selected component and checks its
  readiness. If writing or starting it fails, the API attempts to restore the
  previous configuration and restart the component.

## [v0.6.1] - 2026-09-21

### Changed

- User and admin ACL endpoints now return only unrestricted Super Admin
  entries. Complete synchronized ACL snapshots continue to be retained in the
  database.

## [v0.6.0] - 2026-09-21

### Added

- Session owners can add another PNM administrator to a running VTA, read the
  most recently synchronized ACL and explicitly refresh it from the live VTA.
- Platform admins can inspect and refresh the platform stack's live VTA ACL.
  ACL maintenance is serialized per session, updates a persisted snapshot and
  restarts the VTA after the operation completes.

## [v0.5.0] - 2026-09-18

### Added

- Existing user and admin accounts can link VTA Wallet persona DIDs and use
  SIOPv2 as a second login method. The flow uses durable one-time challenges
  and issues the existing role-specific session cookie after verification.
- SIOP token verification validates Ed25519 signatures and claims against
  authenticated `did:key` or `did:webvh` keys, including `did:webvh` history
  and key rotation.

### Changed

- Accounts with a linked VTA Wallet identity must retain at least one passkey,
  preserving a passkey recovery path.

## [v0.4.0] - 2026-08-31

### Added

- Admin load-test APIs create batches of 1–50 VTA-only sessions, list and
  inspect runs, check every member's live Kubernetes readiness, and tear the
  complete run down. Runs use the existing platform account, and only one run
  may own active resources at a time.
- Load-test runs survive API restarts in an inspectable and retryable state, and
  the database migration links every member session to its run.

### Changed

- Provisioning load tests generate an ephemeral admin DID per run instead of
  requiring an operator-supplied DID.
- VTA-only sessions are marked `running` only after the VTA `/health` readiness
  probe reports a Ready replica.
- Full-stack DID hosting, mediator and VTC deployments now use their HTTP
  readiness endpoints before the provisioning pipeline advances.
- DID-hosting access tokens are cached and authentication is coordinated per
  server, preventing concurrent DID publications from revoking one another. A
  stale-token 401 is re-authenticated and retried once.

## [v0.3.1] - 2026-08-30

### Changed

- Full-stack setups configure mediators with `cors = "any"`, allowing browser
  clients from any origin to connect to them.

## [v0.3.0] - 2026-08-20

### Added

- `GET /setup/{id}/export/configs` and `/setup/{id}/export/logs`, plus the admin
  twins under `/admin/setup-sessions/{id}/`. Each answers a zip holding one
  member per component: its rendered `config.toml`, or its running pod's log
  (last 10000 lines). Read from the pods themselves rather than from anything
  this API stored, so they only answer for what is actually running — a
  component that could not be read is named in an `errors.txt` member, and only
  an empty archive is an error.
- Note that the configs archive carries whatever credentials setup generated
  into those files, the mediator's admin and JWT material in particular. It is
  the same disclosure the portal's admin keys card already makes, in file form.

### Changed

- CORS exposes `Content-Disposition`, so a frontend on another origin can read
  the filename the export routes choose.

## [v0.2.0] - 2026-08-19

### Breaking

- `imagePullSecrets` removed. The images are public, so nothing needs a pull
  secret; a values file still setting it is ignored from this version on.

### Added

- `postgresql.storageClass`. Name a class whose `reclaimPolicy` is `Retain`, so
  a deleted claim does not take the database volume with it. Empty keeps the
  cluster default.

### Changed

- `CORS_ALLOWED_ORIGINS` comes from the environment instead of being pinned in
  the binary, which fixes an install on any domain but ours. The Vite dev ports
  stay allowed unconditionally.
- The wait-for-db initContainer takes `postgresql.image`, pinning it to the same
  exact patch as the database it waits for.

### Removed

- `helm/vtafarm-vault` and `helm/vtafarm-transit`. `vtafarm-k8s` stack 04
  installs both Vaults now, and its `scripts/vault-bootstrap.sh` replaces the
  charts' own bootstrap scripts.
- `scripts/deploy.sh`, whose only caller was the deleted workflow.

## [v0.1.0] - 2026-08-19

First published release. Image and chart on GHCR.
