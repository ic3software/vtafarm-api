# Move a legacy VTA-only session to loopback REST

The operator command keeps the same VTA DID, PVC, image, mediator and DID
hosting path. It removes the public REST service from the current DID document.
The previous URL remains visible in signed WebVH history. **Apply and rollback
both interrupt the agent and a document edit rotates its WebVH update key.**

## Preview

Use the API environment for the target cluster. Check that the current context
in the configured kubeconfig, the database, APP_ENV, CLUSTER_DOMAIN,
CLUSTER_INGRESS_IP, Cloudflare zone and DID hosting identity all belong to
the same environment. In a pod the command uses the pod's service account.
Locally it uses the current context in KUBECONFIG or the default config.
Use the Farm's existing credentials. Keep them out of command arguments.

From the API repository, use the numeric session ID returned by the list.

```sh
go run ./main.go migrate-private-vta --list
go run ./main.go migrate-private-vta --session-id 24 --dry-run
```

The command exits before API startup, schema migration or worker recovery.
Specifying only a session ID also previews. Listing reads PostgreSQL only.
Preview checks live resources, the signed public log, DNS, the running
configuration, recent messaging logs and CLI capabilities without stopping
the workload or writing state. Reading the PVC's authoritative WebVH history
and exercising signing require exclusive access during apply.

Only running, managed VTA-only sessions with Farm-controlled hosting are
eligible. Full stacks, externally published agents, orphaned providers,
load tests, active upgrades and unexpected resources are excluded or refused.
The tool expects the original Farm hostname, standard probes, one VTA
container, a single PVC and a shared HTTPS origin for DID hosting and control.
It leaves image upgrades to the existing upgrade workflow.

## Apply to one session

First verify a wallet can reach the DID over TSP or DIDComm. Check for
REST-only clients, integrations with the URL saved and passkey workflows
that depend on the public origin. Plan a maintenance window and confirm
that the PVC is recoverable. Avoid concurrent placement or configuration
changes.

```sh
go run ./main.go migrate-private-vta --session-id 24 --apply
```

1. The command locks the session row and records the original signed version
   in the Deployment annotation `vtafarm.ic3software.com/private-vta-original`.
   It scales to zero, waits for the old pod to exit and mounts the PVC in a
   temporary pod using the same image and service account.
2. The original config stays on the PVC as
   `config.toml.vtafarm-before-private` with owner-only access. Treat it as a
   secret. The offline VTA signs a version-checked edit removing only the
   matching `VTARest`. Farm verifies the local log, publishes to the saved
   host without forcing a takeover, then verifies the published head.
3. The command removes `public_url`, binds to `127.0.0.1:8100` and keeps
   `services.rest = true`. It switches all three probes to local curl and
   starts one replica. It checks readiness, local health endpoints, a new
   mediator connection event in the VTA logs and the published document.
4. Only after those checks does it remove the managed Ingress, Service and
   proxied A record and clear the three public hostname fields in PostgreSQL.
   Verify an actual wallet round trip afterwards. A connection event alone
   cannot establish end-to-end delivery.

Both `--list` and `--all` exclude Full Stack deployments and VTA-only
sessions whose owners have Full Stack Access. The batch checks the owner's
current grant again before processing each session. An explicit
`--session-id` can still target a VTA-only session regardless of the owner's
grant, including for rollback. It cannot target a Full Stack deployment.

To process multiple eligible sessions, preview with `--all --dry-run` and
use `--all --apply`. Processing is sequential and stops on the first error.
Earlier completed sessions stay private.

## Recovery

External effects survive a database rollback. If publication, readiness or
cleanup fails, inspect the failure and rerun the same command to reconcile.
A single pending signed change matching the intended REST edit can be
republished without signing it twice. Divergent histories require manual
review. Public resources remaining after an error do not guarantee that the
old endpoint is reachable once the listener has changed.

```sh
go run ./main.go migrate-private-vta --session-id 24 --rollback --dry-run
go run ./main.go migrate-private-vta --session-id 24 --rollback
```

Rollback is explicit and limited to one session. Keep the original Deployment
and its annotation. The tool reads the original REST entry from verified
history and adds it to the current document with a new signature if needed.
It restores the public listener, standard HTTP probes, Farm Service, Ingress,
DNS and database fields. It preserves unrelated later configuration changes.
It cannot reverse a key rotation or revoke previously published history.
