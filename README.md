# VTA Farm API

Go REST API backend for managing VTA setup sessions with per-user namespace isolation.

## Tech Stack

| Layer | Choice |
| --- | --- |
| HTTP | Gin |
| ORM | GORM + PostgreSQL driver |
| Migrations | golang-migrate (raw SQL) |
| Database | PostgreSQL 18 |
| K8s client | client-go v0.36 |
| Hot reload | Air |
| Container | Helm (prod) |

---

## Local Development

The API runs directly on your machine, against the **shared PostgreSQL in the dev
cluster** — there is no local database. Running the API locally gives it direct
access to your `~/.kube/config` without any networking workarounds.

The database being shared has consequences worth reading once:
[`docs/shared-dev-database.md`](docs/shared-dev-database.md). It already exists —
`make deploy-db` (re)deploys it and is not something you need for daily work.

### Prerequisites

- Go 1.27+
- [Air](https://github.com/air-verse/air) — `go install github.com/air-verse/air@latest`
- `kubectl` with access to the dev cluster (context `rke2-vtafarm-dev`)

### Setup

1. Copy the example env file:

   ```bash
   cp .env.example .env
   ```

   `DB_*` and `JWT_SECRET` must match the rest of the team — one database means
   one set of accounts, and a token signed with a different secret is rejected.

2. Open the tunnels you need into the dev cluster. Each needs its own terminal
   and stays open while you develop — they reconnect on their own, since
   `kubectl port-forward` drops on pod restarts.

   ```bash
   make forward-db          # localhost:5432 → svc/vtafarm-dev-postgres
   make forward-vault       # localhost:8200 → vault/svc/vault
   make forward-metrics     # localhost:9091 → monitoring/svc/thanos-query
   ```

   Vault is required for VTA setup — the API provisions per-user Vault
   policies/roles. The metrics tunnel is required when developing tenant
   metrics; uncomment `METRICS_QUERY_URL=http://127.0.0.1:9091` in `.env` when
   running this API by itself.

3. Start the API (migrations run automatically on startup):

   ```bash
   make dev
   ```

   The API is now available at `http://localhost:8080`.
   API docs: `http://localhost:8080/docs`

4. Start the placement worker in another terminal when developing the Admin
   placement page or testing gated VTA Pods:

   ```bash
   make dev-placement
   ```

   The worker reads the same `.env`, database tunnel, and kubeconfig as the
   API. Keep `PLACEMENT_MODE=disabled` for normal shared-cluster development;
   this updates node classifications and reports without moving Pods. Use
   `canary` only after coordinating the numeric session IDs with the team. The
   command also refuses to start unless the active kubectl context is
   `rke2-vtafarm-dev`.

   When starting the complete workspace from its parent directory,
   `make dev` and `make dev-tunnel` start this worker automatically in
   the same `PLACEMENT_MODE` configured for the API in `.env`. To override both
   the API and worker for one run:

   ```bash
   DEV_PLACEMENT_MODE=canary make dev-tunnel
   ```

   Put the corresponding `PLACEMENT_CANARY_SESSION_IDS` in this repository's
   `.env`. The override is deliberately applied to both processes; allowing the
   API to accept plans while the worker is disabled would leave every task in
   `requested`. `make status`, `make logs`, and `make down` in the workspace
   include the placement process as well. Do not run the local worker when an
   in-cluster placement Deployment is already enabled with different
   configuration; both instances participate in the same leader election.

   The workspace also starts the backup worker against `rke2-vtafarm-dev`.
   It defaults to a dry run at startup and daily at 04:00 UTC. Copy the
   `LONGHORN_BACKUP_CLEANUP_*` settings from `.env.example` to `.env` and
   restart the worker after edits. To run it separately, use
   `make dev-backup-cleanup`. The workspace log is `.dev/logs/backup-cleanup.log`.

   **Setting `LONGHORN_BACKUP_CLEANUP_DRY_RUN=false` allows permanent deletion**
   using your local credentials. The grace period starts at the first writable
   observation of a missing volume. Only one developer should enable writes
   on the shared cluster. Disabling or suspending cleanup skips the startup
   scan and scheduled runs.

5. (Optional) Generate a DID hosting keypair (required only if DID hosting is enabled):

   ```bash
   make gen-keypair
   ```

   Copy the two output lines (`DID_HOSTING_PRIVATE_KEY` and `DID_HOSTING_DID`) into your `.env`,
   then register the DID in the did-hosting service Access Control with **role=Service**.

6. Create the first admin enrollment token — run in a separate terminal while the API is running:

   ```bash
   make enroll
   ```

   This prints a 24-hour single-use token. Pass it to your frontend enrollment page, or call the API directly:

   ```bash
   # Consume the token — creates the admin account and sets vtafarm_admin cookie
   POST /api/v1/admin/enroll/<token>

   # Then register a passkey (use the returned JWT as Authorization: Bearer)
   POST /api/v1/admin/passkeys/register/begin
   POST /api/v1/admin/passkeys/register/complete?name=MyKey
   ```

   To create additional admins, an authenticated admin calls `POST /api/v1/admin/admins`, which returns a new enrollment token.

### Environment Variables

Copy `.env.example` and adjust as needed:

| Variable | Default | Notes |
| --- | --- | --- |
| `APP_PORT` | `8080` | HTTP listen port |
| `APP_ENV` | `development` | Set to `production` to disable `/docs` |
| `DB_HOST` | `localhost` | The `make forward-db` tunnel to the shared dev database |
| `DB_NAME` | `vtafarm` | |
| `JWT_SECRET` | _(required)_ | HS256 signing secret — must match the team, see below |
| `FARM_DID` | _(empty)_ | Public `vtafarm-auth` DID used as the VTA Claim sender/recipient |
| `FARM_SIGNING_KEY` | _(empty)_ | Base64-encoded Ed25519 seed for the Farm DID's dedicated `assertionMethod` key |
| `TRUST_TASK_BASE` | _(empty)_ | Public base URL advertised by the Farm DID's `TrustTaskHTTPS` service |
| `LINK_HOST` | `https://link.trustoverip.org` | VTI trigger-link origin |
| `SIGN_IN_PORTAL_URL` | _(empty)_ | Exact public login URL advertised by the Farm DID's `SignInPortal` service; Keyring sign-in stays disabled when missing or mismatched |
| `FARM_DISPLAY_NAME` | `VTA Farm` | Name Keyring shows during wallet approval |
| `ORCHESTRATOR_RESUME` | `true` | Re-attach interrupted sessions, pools, and upgrades at startup. Set `false` locally — see [`docs/shared-dev-database.md`](docs/shared-dev-database.md) |
| `CLUSTER_INGRESS_IP` | _(required)_ | Public IPv4 address of the cluster's Traefik LoadBalancer, used by cluster DNS for Full Stack and public VTA-only ingress hostnames |
| `CLOUDFLARE_API_TOKEN` | _(optional)_ | Used for Full Stack DNS and public VTA-only DNS records |
| `CLOUDFLARE_ZONE_ID` | _(optional)_ | Used for Full Stack DNS and public VTA-only DNS records |
| `KUBECONFIG` | _(empty)_ | Auto-detects `~/.kube/config` when empty |
| `K8S_NAMESPACE_PREFIX` | `vtafarm-user` | Per-user namespace: `vtafarm-user-{userID}` |
| `METRICS_QUERY_URL` | _(empty)_ | Thanos Query base URL; use `http://127.0.0.1:9091` with `make forward-metrics`. Empty disables tenant metrics |
| `PLACEMENT_HEALTH_PORT` | `8081` | Local worker health endpoint; the Helm probe uses the same default |

### VTA Farm DID

VTA Farm signs Trust Task replies with a dedicated key published in its
`vtafarm-auth` DID. Do not reuse the DID-hosting admin credentials.

1. Select the controlling VTA and, if needed, create the Farm DID:

   ```bash
   pnm vta use <farm-vta-slug>
   pnm did-mgmt servers list
   pnm contexts create --id vtafarm-auth --name vtafarm-auth
   pnm did-mgmt dids create \
     --context vtafarm-auth \
     --path vtafarm-auth \
     --server <server-id>
   ```

2. Generate the signing key and updated DID document:

   ```bash
   make gen-farm-key \
     FARM_DID='did:webvh:<scid>:<did-host>:vtafarm-auth' \
     TRUST_TASK_BASE='https://<api-host>/trust-task' \
     SIGN_IN_PORTAL_URL='https://<frontend-host>/login'
   ```

   Keep `FARM_SIGNING_KEY` secret. The command validates the existing public
   history and preserves its keys and services.

3. Publish the generated JSON through the controlling VTA:

   ```bash
   pnm did-mgmt dids edit \
     --did 'did:webvh:<scid>:<did-host>:vtafarm-auth'
   ```

   Replace the editor contents with the generated JSON, then save and confirm.
   PNM signs and appends the new history entry; never overwrite `did.jsonl`
   directly.

4. Verify the update and configure the API with the key from the same run:

   ```bash
   curl --fail --silent https://<did-host>/vtafarm-auth/did.jsonl | jq -s '.[-1]'
   ```

   ```dotenv
   FARM_DID=did:webvh:<scid>:<did-host>:vtafarm-auth
   FARM_SIGNING_KEY=<base64-encoded-32-byte-ed25519-seed>
   TRUST_TASK_BASE=https://<api-host>/trust-task
   LINK_HOST=https://link.trustoverip.org
   SIGN_IN_PORTAL_URL=https://<frontend-host>/login
   FARM_DISPLAY_NAME=VTA Farm
   ```

Keep the VTA state and signing key persistent. The API disables VTA Claim when
the configured key or Trust Task endpoint does not match the public DID, and
keeps Keyring sign-in disabled until `SignInPortal` also matches.

Keyring mobile implementations and acceptance testers must follow the separate
[VTA acquisition](docs/mobile-connection-app-api.md) and
[sign-in](docs/keyring-app-sign-in-contract.md) contracts. They share the Farm
DID and Trust Task endpoint but use different trigger flows and task state
machines. In frontend development mode, each VTA claim replaces the private
local test identity, and the sign-in helper loads the identity from the latest
claim.

### Generating JWT_SECRET

```bash
openssl rand -base64 32
```

### Migration Workflow

```bash
make migrate-new NAME=add_users_table   # create a new migration pair
make migrate                             # apply pending migrations
make migrate-down                        # roll back one step
```

---

## Public REST access for VTA-only agents

New agents start private. Owners of running, Farm-hosted VTA-only agents can
disable an existing endpoint under **Settings → Public REST Access**, even if
they no longer have Full Stack Access. Enabling or re-enabling an endpoint
requires Full Stack Access. The switch requires Cloudflare, Kubernetes and Farm
DID hosting. External publishers manage their own DID logs and cannot use it.

The worker briefly stops the VTA for an exclusive edit. Each signed change
rotates the WebVH update key. Disabling removes the public route, but the URL
remains in signed history. Verify wallet messaging through the mediator before
disabling. REST-only integrations will lose access. Owners with Full Stack
Access can enable the endpoint again ten minutes after disabling it.

Poll `GET /api/v1/setup/{id}` after `PUT /api/v1/setup/{id}/public-rest`.
An interrupted change resumes when `ORCHESTRATOR_RESUME` is on. If a change
fails, the endpoint may still be public. Retry the desired action and check
the worker logs for the session if it fails again. DNS and wallet caches can
outlive a successful check. Verify an actual wallet round trip after switching.

See [Move a legacy VTA-only session to loopback REST](docs/migrate-private-vta.md)
for preview, migration and rollback commands.

## Automatic image rollback

Image upgrades restore the task's recorded previous image when the target
container is in `CrashLoopBackOff` with at least three restarts, or when the
rollout fails to become ready within five minutes. Restarts are counted per
container, not per poll; terminating pods and pods using a different image are
ignored. This check runs during the upgrade, not as ongoing monitoring after a
successful rollout.

The batch pauses on failure. The task moves through `rolling_back` to
`rolled_back` only after the old image is ready; a failed restoration becomes
`rollback_failed` and includes the failure reason. Recovery waits up to five
minutes and survives API restarts, including paused/cancelled batches. Existing
terminal failures are not automatically retried. No schema migration is needed.

Rollback restores the image only. It does not undo writes to PVCs, databases,
or Vault. Use immutable image tags/digests and back up data before upgrades
that change storage formats.

## Releasing

Publishing a version to GHCR: [`docs/release.md`](docs/release.md).

## Production Deployment

The production stack is deployed to a Kubernetes cluster (RKE2) via Helm.

### 1. TLS — Wildcard Certificate via cert-manager (one-time cluster setup)

All VTA sessions share a single `*.firstperson.dev` wildcard certificate managed by
cert-manager. Traefik serves it as its default certificate, so no per-Ingress TLS
configuration is needed.

#### Step 1 — Create the Cloudflare API token Secret

The token needs **Zone → Zone → Read** and **Zone → DNS → Edit** permissions on `firstperson.dev`.

```bash
kubectl create secret generic cloudflare-api-token \
  --namespace=cert-manager \
  --from-literal=api-token='<CLOUDFLARE_API_TOKEN>'
```

#### Step 2 — Apply ClusterIssuer

```bash
kubectl apply -f k8s/tls/clusterissuer.yaml
```

Verify it registered with Let's Encrypt:

```bash
kubectl get clusterissuer letsencrypt-prod
```

#### Step 3 — Apply Certificate

```bash
kubectl apply -f k8s/tls/certificate.yaml
```

cert-manager will complete the DNS-01 challenge (adds a `_acme-challenge.firstperson.dev`
TXT record to Cloudflare, then removes it) and store the issued certificate.
Check status with:

```bash
kubectl get certificate -n kube-system firstperson-dev-wildcard
```

The Certificate issues into `kube-system` — Traefik's own namespace — because a
TLSStore can only reference a Secret alongside it. Adjust both files if Traefik
runs elsewhere in your cluster.

#### Step 4 — Configure Traefik

Two things: the controller's entrypoints, and the default certificate.

**Entrypoints — through Rancher, not kubectl.** All fpp clusters are
Rancher-managed, and Rancher owns the `HelmChartConfig` object
(`objectset.rio.cattle.io/owner-name: managed-chart-config`). A `kubectl apply`
holds until the next sync or upgrade and is then reverted — this is exactly
what kept wiping ingress-nginx's `default-ssl-certificate`. Put the values in
the cluster spec so they survive:

Rancher UI → Cluster Management → the cluster → Edit YAML → `rkeConfig.chartValues`:

```yaml
rkeConfig:
  chartValues:
    rke2-calico: {}                 # other charts' entries — leave them alone
    rke2-traefik:
      ingressClass:
        isDefaultClass: true
      ports:
        web:
          http:
            redirections:
              entryPoint:
                to: websecure
                scheme: https
                permanent: true
        websecure:
          http:
            tls:
              enabled: true
```

Add these keys, do not replace the map — the siblings are other charts' values.

The chart ships no values schema, so a key that is misspelled or one level off
is accepted, produces no argument, and looks exactly like a working config.
Verify against the rendered args, never against what you typed.

On a cluster Rancher does not manage, the same values are in
`k8s/tls/rke2-traefik-config.yaml` — `kubectl apply` that instead.

**The default certificate** is a plain CRD object, not chart config, so Rancher
never touches it:

```bash
kubectl apply -f k8s/tls/tlsstore-default.yaml
```

After this every Ingress gets HTTPS and an HTTP→HTTPS redirect with no
annotation, `tls:` block or cert-manager annotation of its own.

Verify before going further — this is the step whose failure shows up several
minutes later as a mediator crash loop rather than as a TLS error.

**Test against the origin, not the hostname.** Managed and platform records are
_proxied_ through Cloudflare, so plain `curl https://<hostname>` reports
Cloudflare's edge certificate (issuer: Google Trust Services) and Cloudflare's
status code — it tells you nothing about the cluster. Pin the node IP:

```bash
IP=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')

# 1. The certificate the cluster itself serves — Let's Encrypt, not TRAEFIK DEFAULT CERT
openssl s_client -connect "$IP":443 -servername <a dids hostname> </dev/null 2>/dev/null \
  | openssl x509 -noout -issuer

# 2. Routing. Pick a path the component actually serves: / on dids, /health on a
#    VTA. A 404 on / from a VTA is correct and means nothing is wrong.
curl -skI --resolve <a dids hostname>:443:"$IP" https://<a dids hostname> | head -1

# 3. The redirect really applied (see the note in rke2-traefik-config.yaml —
#    a mistyped values path fails silently)
kubectl -n kube-system get ds rke2-traefik \
  -o jsonpath='{.spec.template.spec.containers[0].args}' | tr ',' '\n' | grep redirections
```

Note the ADDRESS column of `kubectl get ingress` stays **empty** under Traefik in
this layout, and that is not a fault — see the `publishedService` note in
`k8s/tls/rke2-traefik-config.yaml`. Read the CLASS column instead.

#### Step 5 — Migrating an existing cluster off ingress-nginx

Only when the cluster already ran sessions. vtafarm-api never updates an Ingress
after creating it, so pre-existing ones keep `ingressClassName: nginx` and
Traefik ignores them:

```bash
KUBE_CONTEXT=rke2-vtafarm-dev ./scripts/migrate-ingress-to-traefik.sh           # dry run
KUBE_CONTEXT=rke2-vtafarm-dev ./scripts/migrate-ingress-to-traefik.sh --apply
```

### 2. HashiCorp Vault (one-time, before the API)

Each VTA's master seed is stored in HashiCorp Vault, which `vtafarm-k8s` stack
04 deploys — not this repo. Its runbook is `docs/vault.md` there, and it has to
be installed and bootstrapped **before** the API: the API needs the
`vtafarm-api-vault` Secret that `scripts/vault-bootstrap.sh farm` produces.

### 3. Provide the API Secrets (one-time per environment)

Production and staging secrets are managed by Stack 05 in the `vtafarm-k8s`
repository. Before deploying VTA Claim, update that stack's secret schema to
provide `FARM_SIGNING_KEY` in `vtafarm-api-secrets`, then set a different value
for each environment in its ignored `terraform.tfvars`. Generate each seed and
the matching merged public DID document with `make gen-farm-key
FARM_DID='did:webvh:...' TRUST_TASK_BASE='https://<api-host>/trust-task'
SIGN_IN_PORTAL_URL='https://<frontend-host>/login'`, then
publish it with `pnm did-mgmt dids edit` from the controlling VTA.

Standalone Helm consumers must create `vtafarm-api-secrets` through their own
secret-management system before installing the chart. Do not store secret
values in Helm values or Git.

### 4. Create the PostgreSQL Secret (one-time)

```bash
kubectl create secret generic vtafarm-api-postgresql \
  --from-literal=postgres-password='your-strong-password' \
  --namespace=default
```

### 5. Deploy with Helm

```bash
make deploy \
  DOCKER_USERNAME=your-dockerhub-username \
  TAG=$(git rev-parse --short HEAD)
```

With a custom namespace:

```bash
make deploy \
  DOCKER_USERNAME=your-dockerhub-username \
  TAG=$(git rev-parse --short HEAD) \
  NAMESPACE=vtafarm
```

**Uninstall:**

```bash
helm uninstall vtafarm
```

### 6. Run Migrations in the Cluster

```bash
kubectl exec -it deployment/vtafarm \
  -n <namespace> -- go run ./cmd/migrate up
```

### Production Kubernetes RBAC

When deploying via Helm (`make deploy`), the ClusterRole below is created
automatically. For **test clusters or manual setups**, apply it by hand.

The master seed is stored in HashiCorp Vault (deployed by `vtafarm-k8s`), not a
Kubernetes Secret, so vtafarm-api needs no secrets permissions and there is no
`vtafarm-vta-secret-manager` ClusterRole.

The API server pod needs a `ClusterRole` with these permissions (managed by the Helm chart as `{{ .Values.name }}`):

```yaml
rules:
- apiGroups: [""]
  resources: ["namespaces", "serviceaccounts"]
  verbs: ["get", "list", "create", "delete"]
- apiGroups: [""]
  resources: ["pods", "pods/log"]
  verbs: ["get", "list", "watch", "create", "delete"]
- apiGroups: [""]
  resources: ["pods/exec"]
  verbs: ["create"]
- apiGroups: ["rbac.authorization.k8s.io"]
  resources: ["roles", "rolebindings"]
  verbs: ["get", "list", "create", "delete"]
- apiGroups: [""]
  resources: ["configmaps"]
  verbs: ["get", "list", "create", "delete"]
- apiGroups: [""]
  resources: ["persistentvolumeclaims"]
  verbs: ["get", "list", "create", "delete", "watch"]
- apiGroups: [""]
  resources: ["services"]
  verbs: ["get", "list", "create", "delete"]
- apiGroups: ["batch"]
  resources: ["jobs"]
  verbs: ["get", "list", "create", "delete", "watch"]
- apiGroups: ["apps"]
  resources: ["deployments"]
  verbs: ["get", "list", "create", "update", "delete", "watch"]
- apiGroups: ["networking.k8s.io"]
  resources: ["ingresses"]
  verbs: ["get", "list", "create", "update", "delete", "watch"]
- apiGroups: ["cert-manager.io"]
  resources: ["certificates"]
  verbs: ["get", "list", "watch", "create", "delete"]
- apiGroups: ["traefik.io"]
  resources: ["middlewares"]
  verbs: ["get", "list", "create", "delete"]
```

## Operations and optimization

- [Kubernetes workload placement](docs/kubernetes-workload-placement.md)
  documents Pod scheduling policy, RWO volume safety, and the bounded manual
  rebalance runbook.
- [VTA Farm optimization checklist](docs/vtafarm-optimization-checklist.md)
  tracks the prioritized reliability, storage, observability, and capacity
  improvements identified after the staging incident.

## License

VTA Farm is licensed under the [Apache License 2.0](LICENSE). See [NOTICE](NOTICE) for attribution.
Contributions are welcome under the terms in [CONTRIBUTING.md](CONTRIBUTING.md).
