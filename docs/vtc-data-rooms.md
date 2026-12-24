# Community data rooms on a farm-hosted VTC

How to turn on community-owned data rooms for the VTC that a `full_stack` session runs.
For the short version, and for every other feature (groups, elections, the landing page,
the logo), see [`vtc-feature-guide.md`](vtc-feature-guide.md). The room feature itself is documented in the VTI repository
(`docs/03-vtc/community-rooms.md`, `docs/02-vta/data-rooms.md`); this page covers only
what the farm changes about the procedure: where the config lives, how it is edited, what
a restart really is, and how to reach the store while the daemon is stopped.

## Contents

- [1. How the farm runs the VTC](#1-how-the-farm-runs-the-vtc)
- [2. What a config change does to the pod](#2-what-a-config-change-does-to-the-pod)
- [3. Before you start](#3-before-you-start)
- [4. Step 1 — the VTC configuration](#4-step-1--the-vtc-configuration)
- [5. Step 2 — the VTC's entry at its VTA](#5-step-2--the-vtcs-entry-at-its-vta)
- [6. Step 3 — a step-up factor for the administrator](#6-step-3--a-step-up-factor-for-the-administrator)
- [7. Step 4 — create the room and offer places](#7-step-4--create-the-room-and-offer-places)
- [8. Accepting an offer as a member](#8-accepting-an-offer-as-a-member)
- [9. Troubleshooting](#9-troubleshooting)

---

## 1. How the farm runs the VTC

A `full_stack` session puts four components in the owner's namespace,
`vtafarm-user-<userID>`: the VTA, the DIDComm/TSP mediator, the `did:webvh` hosting
daemon and the VTC (`docs/full-stack-setup-design.md` §2). The VTC is mandatory in that
mode and is wired to the other three; nothing about it is shared with other sessions.

Everything the VTC is made of carries one name, `fs-<sessionID>-vtc`
(`internal/k8s/fullstack_names.go`):

| Resource | What it is |
| --- | --- |
| Deployment `fs-<sid>-vtc` | one replica, container command `vtc`, working directory `/work/vtc`, port 8200, readiness, liveness and startup probes on `GET /health`, ServiceAccount `vta` (it reads its key bundle from Vault at every boot), pod labels `app=fs-vtc,session-id=<sid>` |
| PVC `fs-<sid>-vtc` | 200 Mi, ReadWriteOnce, Longhorn, mounted at `/work/vtc` |
| Service + Ingress `fs-<sid>-vtc` | `https://vtc-<name>.<zone>` (fixed label `vtc.` on a platform or custom domain) |

On the PVC, written by the setup Jobs (`internal/setup/orchestrator_vtc.go`):

```text
/work/vtc/
  config.toml        the VTC's runtime configuration — the file this page edits
  data/              the fjall store (ACL, members, rooms, …) and the VTC's own DID log
  setup-key.json     the ephemeral provisioning key, consumed at setup and never used again
```

The VTC's keys are **not** on the PVC. `vtc setup --from` stored its key bundle in Vault
(`vtc/user-<id>/session-<id>/key-bundle`), and the daemon fetches it with kubernetes
auth every time it starts.

The setup recipe (`internal/setup/templates_vtc.go`) fixes the values the rooms
configuration has to agree with:

| In `config.toml` | Value in the farm | Why it matters here |
| --- | --- | --- |
| `vta_did` | the session's own VTA | the community's rooms are founded and signed by this VTA |
| `vta_context` | `<vtc_name>` (the `context` the recipe passed) | the VTA context that holds the VTC's own DID; `[rooms.community] context` must be this or a context beneath it |
| `[webvh] server_id` | `dids` | the session's DID-hosting daemon, registered at the VTA under that id by `step_vta_register_dids` |
| `[messaging] mediator_did` | the session's mediator | `[rooms.community] mediator_did` defaults to it |
| `[acl] single_admin_mode` | `true` | your own step-up stands in for a second administrator's consent (VTI-APV-022) |

The VTC's DID is `did:webvh:<scid>:dids-<name>.<zone>:<vtc_name>-vtc` (or
`dids.<zone>` on a platform or custom domain). The portal shows it on the session's
outputs as **VTC DID**, and `GET /api/v1/setup/:id` returns it as `vtc_did`.

At the VTA, `step_vtc_acl_grant` created the context `<vtc_name>` with the ephemeral
setup key as a one-hour hand-off admin. That key is gone. The VTC's own DID holds **no
entry of its own** at the VTA after setup; it never needed one until now, and §5 adds it.

## 2. What a config change does to the pod

The farm has no `kubectl edit` for `config.toml`. The file is on a ReadWriteOnce PVC, and
the running daemon holds the fjall lock on `data/`, so the farm edits it in a
maintenance window (`internal/handler/setup_config.go`, surfaced in the portal as the
**Configuration** card on the session's **Settings** tab, and on the admin panel's
**Platform stack → Settings** for the platform stack):

1. **Read**: `cat /work/vtc/config.toml` through `exec` in the running pod. The editor
   shows exactly what the daemon last started with.
2. **Validate**: the content must parse as TOML and stay under 192 KiB. That is all the
   farm checks; it does not know the VTC's schema.
3. **Apply & restart**:
   - scale `fs-<sid>-vtc` to 0 and wait for its pods to be gone (two minutes at most);
   - run a short Job (`fs-<sid>-config-update`) that mounts the PVC, copies the current
     file to `config.toml.vtafarm-backup`, writes the new content to a temporary file and
     renames it into place (an atomic replace);
   - scale back to 1 and wait for the readiness probe, allowing at most three crash
     restarts;
   - if the pod never becomes ready, or the write Job fails, the previous content is
     written back the same way and the daemon restarted on it. The response says
     whether the rollback succeeded.
   - Only one maintenance window runs per session at a time, and none while an upgrade
     is in progress.

**So "the pod restarts on every config change" is by design, and it is the safe order**:
the old process is gone before anything touches the volume, and the new process starts
on the new file. A new `vtc` started before the old one has released the store's lock
panics with `Store(Locked)`; the farm's window cannot make that mistake.

**Killing the pod in k9s (`ctrl-k`)** is a plain restart, not a config change: the
Deployment replaces the pod, which comes back on whatever `config.toml` is on the PVC.
Two things to know:

- The ReplicaSet controller creates the replacement as soon as the old pod begins
  terminating. The VTC drains on SIGTERM within the 30-second grace period, and in that
  overlap the new container can land on the same node, open the store first and die with
  `Store(Locked)`. Kubernetes restarts it with back-off and it comes up cleanly once the
  old pod has exited. One such crash in the pod's history after a `ctrl-k` is noise, not a
  fault.
- For anything that needs the store **offline** (§6), do not rely on `ctrl-k`. Scale the
  Deployment to 0 and wait for the pod to be gone, which is what the farm itself does:

  ```bash
  NS=vtafarm-user-<userID>; SID=<sessionID>
  kubectl -n "$NS" scale deploy "fs-$SID-vtc" --replicas=0
  kubectl -n "$NS" wait --for=delete pod -l "app=fs-vtc,session-id=$SID" --timeout=120s
  # … offline work on the PVC …
  kubectl -n "$NS" scale deploy "fs-$SID-vtc" --replicas=1
  kubectl -n "$NS" rollout status deploy "fs-$SID-vtc" --timeout=120s
  ```

  While the VTC is at 0 replicas the farm's own operations on that session (config
  editor, upgrades, re-issued install links) will refuse or wait, and the farm's status
  checks see the VTC as down. Keep the window short.

Upgrading the VTC image from the **Versions** card is also a restart. `config.toml` and
the store are on the PVC and survive it, so the rooms configuration persists across
upgrades.

## 3. Before you start

- **A current VTC image and a current wallet.** Use the **Versions** card on the
  Settings tab to move the VTC to the current image first. The VTC and the wallet
  extension have to speak the same versions of the room and step-up tasks, so an old
  wallet build against a new VTC (or the reverse) fails with an *unsupported version* or
  *cannot be signed for a page* message. Update whichever is older. The image tag is on
  the Deployment:

  ```bash
  kubectl -n "$NS" get deploy "fs-$SID-vtc" -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}'
  ```

- **`pnm` connected to the session's VTA** as an administrator. In a `full_stack`
  session the owner's `pnm setup` DID was imported as the VTA's super admin
  (`step_import_admin_did`); for the platform stack, any farm admin who submitted their
  DID through the admin panel has the same. `pnm vta list` shows the slug;
  `pnm -v <slug>` selects it below.
- **A console administrator with a step-up factor.** Creating a community room and
  offering places are step-up operations (§6).
- **The identifiers**: the namespace and session id (the admin panel's session view, or
  `kubectl get deploy -A -l app=fs-vtc`), the `vtc_name`, and the VTC DID (the session's
  **VTC DID** output, or `kubectl -n "$NS" exec deploy/fs-$SID-vtc -- sh -c 'grep -E
  "^(vta_context|vtc_did|did)\b" config.toml'`).

## 4. Step 1 — the VTC configuration

Open the session's **Settings** tab → **Configuration** → **VTC**. The editor loads the
live `config.toml`. Find the `[rooms]` header (the setup recipe leaves it empty) and add
the two sections below it. Every key in `[rooms.community]` and `[rooms.files]` is
checked against its schema at start (`deny_unknown_fields`); a misspelled key fails the
startup validation and the farm rolls the file back.

```toml
[rooms]

[rooms.community]
context      = "<vtc_name>"   # the VTA context holding the VTC's own DID — the same value as vta_context above
webvh_server = "dids"         # publish each room's did:webvh on the session's own hosting daemon
# mediator_did = "<DID>"              # default: [messaging] mediator_did — leave unset
# authority_valid_days = 365          # the community's own admin authority over each room
# authority_renew_within_days = 30    # renew it this long before it lapses
# removal_grace_days = 30             # a removed room's records are purged after this

[rooms.files]
local_storage_bases = ["/work/vtc/room-storage"]   # where an administrator may place a `local` storage root
blob_dir            = "/work/vtc/room-blobs"       # the default `local` storage, seeded on first start
# storage_capacity_bytes = 104857600               # see the note on the PVC below
```

Why these values:

- **`context`** must cover the context the VTC's DID lives in. The VTA acts on a
  community room *as the community*, which it does only for a DID it holds in a context
  the caller's entry covers. The farm minted the VTC's DID in `<vtc_name>`, so that is the
  context.
- **`webvh_server = "dids"`** names the hosting server **as registered at the VTA**, not
  the daemon's hostname. `step_vta_register_dids` registered the session's daemon under
  the id `dids`, and the VTC's own `[webvh] server_id` already uses it. Without the key,
  each room's DID is minted serverless and the VTC serves its log itself at
  `<public_url>/room-dids/<id>/did.jsonl`; that also works, but the daemon is already there.
- **`[rooms.files]`** is off until the section exists, and the console's *Room files are
  off* card says so. Both paths are on the PVC, which is the only writable volume the
  pod has. The `blob_dir` default would have been `data/room-blobs`, beside the store; a
  sibling directory keeps the store's own directory to the store.

**The PVC is 200 Mi.** The fjall store, the DID log and now every uploaded file share it,
and the VTC does not meter the volume for you: set `storage_capacity_bytes` to what you
are prepared to give rooms on it, or grow the claim first. All three Longhorn storage
classes allow expansion:

```bash
kubectl -n "$NS" patch pvc "fs-$SID-vtc" -p '{"spec":{"resources":{"requests":{"storage":"2Gi"}}}}'
```

Longhorn grows the volume and its filesystem; doing it while the VTC is scaled to 0 (§2),
or just before the config apply that restarts the pod anyway, keeps you off the online
expansion path. The
farm creates claims at 200 Mi and never shrinks or regrows an existing one
(`internal/k8s/pvc_sizes.go`), so the new size sticks.

**Backups.** A VTC backup export (`vtc/backup/*`) carries the file *index*, never the
bytes. In the farm the whole PVC is one Longhorn volume, and Longhorn's scheduled backups
(`vtafarm-k8s/docs/backup-restore.md`) cover `room-blobs` and the store together.

Click **Validate**, tick the confirmation, then **Apply & restart**. The card reports
*Configuration applied. VTC passed its readiness check.* when the daemon is back. If it
reports a startup failure and a rollback, the message carries the daemon's reason; the
usual ones are a typo in a key name or a `local_storage_bases` entry that is not an
absolute path.

Confirm from the console: open `https://vtc-<name>.<zone>/admin/`, **Data rooms**. The
*Room files are off* card is gone and a **Community rooms** tab is present.

## 5. Step 2 — the VTC's entry at its VTA

The VTA founds each room's group with the VTC's DID as the owner's leaf, mints the room's
DID, issues the room's credentials and writes each room's profile. For that the **VTC's
own DID** needs an ACL entry at the VTA that covers `<vtc_name>` and carries `key-mint`,
`credential-write`, `vault-write` and `room-open`. `initiator` is the role that carries all
four; the entry is narrowed to them.

This is an online change against the running VTA; nothing restarts.

If the community will also use **groups**, add `sign-document` to the capability list in
every command below; `vtc-feature-guide.md` §5 has the combined command.

The console helps here. Until the entry is right, **Data rooms → Community rooms** shows
the configuration snippet that is missing, and a refused create shows the `pnm` commands
that fix it, filled in with this VTC's DID and contexts.

```bash
VTC="did:webvh:<scid>:dids-<name>.<zone>:<vtc_name>-vtc"
pnm -v <slug> acl get "$VTC"                      # expect: no entry
pnm -v <slug> acl create --did "$VTC" --role initiator --contexts <vtc_name> \
    --capabilities key-mint,credential-write,vault-write,room-open \
    --label "community (rooms)"
pnm -v <slug> acl list --context <vtc_name> --direction any      # check
```

If `acl get` does find an entry (a storage config of kind `vta-account` gives the VTC an
`application` entry, for instance), change it in place rather than adding a second one:

```bash
pnm -v <slug> acl change-role --did "$VTC" --from application --to initiator
pnm -v <slug> acl update "$VTC" --contexts <vtc_name> \
    --capabilities key-mint,credential-write,vault-write,room-open,external-auth-use
```

`--capabilities` sets the exact list, so keep whatever else the VTC already uses at its
VTA (`external-auth-use` for `vta-account` storage, `sign-jws` for an OpenID4VP verifier).
`vault-read` is only needed to renew the authority over a room created before renewal
shipped, which no farm VTC has.

Do not confuse this with the farm's own **co-admin grant** Job (`fs-<sid>-vta-acl`,
`docs/platform-stack-admin-grant-design.md`). That path scales the VTA to 0 and writes an
*administrator* entry offline because the farm holds no admin credential of its own. You
do hold one, so you use it, online.

## 6. Step 3 — a step-up factor for the administrator

Creating a community room and offering a place in it are step-up operations: the console
asks the VTC for a challenge bound to that one operation, and the answer has to come
from the administrator's own additional factor, a passkey or a step-up approver (the
wallet's approver identity, unlocked by WebAuthn). `single_admin_mode` does not waive
this; it waives the *second administrator's consent*, which the step-up replaces.

Most farm administrators already hold a factor, because of how the install was claimed:

| How you became the first administrator | Your factor | Where to see it |
| --- | --- | --- |
| opened the install link and registered a **passkey** | that passkey | **My passkeys** |
| opened the install link and claimed it **with the wallet** under your own DID | an approver, enrolled at the claim (`enrolledVia: install`) | **My passkeys → Approver devices** |

If the identity you use for rooms holds neither, the console refuses with *holds no step-up factor* and
names the two routes. In order of preference:

1. **An invite from an administrator who does hold a factor**, online, no downtime:
   **Members → the member → Invite to enrol an approver**. In single-admin mode the
   inviter can be another of your own identities (your passkey login), stepping up with
   its own factor. A current VTC also issues this invite by itself when someone is made
   an administrator, single-admin mode included: the requester sees the URL and a claim
   code once, on the completed action in **Actions**, and passes the code to the new
   administrator by a separate channel.
2. **Offline, with the daemon stopped**: `vtc admin enrol-approver`. In the farm that is a
   Job against the PVC inside a scale-down window. The command reads `config.toml` and
   opens the store directly; it needs no Vault access, so the ServiceAccount is the same
   one the farm's own config-update Job uses.

   ```bash
   NS=vtafarm-user-<userID>; SID=<sessionID>
   SUBJECT="did:webvh:…"                       # the administrator who needs the factor
   IMAGE=$(kubectl -n "$NS" get deploy "fs-$SID-vtc" -o jsonpath='{.spec.template.spec.containers[0].image}')

   kubectl -n "$NS" scale deploy "fs-$SID-vtc" --replicas=0
   kubectl -n "$NS" wait --for=delete pod -l "app=fs-vtc,session-id=$SID" --timeout=120s

   kubectl -n "$NS" apply -f - <<EOF
   apiVersion: batch/v1
   kind: Job
   metadata:
     name: fs-$SID-vtc-enrol-approver
   spec:
     backoffLimit: 0
     ttlSecondsAfterFinished: 3600
     template:
       spec:
         restartPolicy: Never
         serviceAccountName: vta
         containers:
           - name: vtc
             image: $IMAGE
             workingDir: /work/vtc
             command: ["vtc", "admin", "enrol-approver", "--did", "$SUBJECT", "--ttl", "3600"]
             env:
               - { name: NO_COLOR, value: "1" }
             volumeMounts:
               - { name: vtc-data, mountPath: /work/vtc }
         volumes:
           - name: vtc-data
             persistentVolumeClaim:
               claimName: fs-$SID-vtc
   EOF

   kubectl -n "$NS" wait --for=condition=complete "job/fs-$SID-vtc-enrol-approver" --timeout=120s
   kubectl -n "$NS" logs "job/fs-$SID-vtc-enrol-approver"      # the enrolment URL and the claim code
   kubectl -n "$NS" delete job "fs-$SID-vtc-enrol-approver"

   kubectl -n "$NS" scale deploy "fs-$SID-vtc" --replicas=1
   kubectl -n "$NS" rollout status deploy "fs-$SID-vtc" --timeout=120s
   ```

   If the Job's log says the daemon is still running, the pod had not finished
   terminating: wait for `kubectl get pod -l app=fs-vtc,session-id=$SID` to show nothing
   and re-apply the Job. The invite lives one hour. The subject opens the URL, types the
   claim code, and the wallet signs the redemption as their DID while its approver
   identity signs the enrolment statement; keep the URL and the code on different
   channels if the subject is someone else.

   This is a break-glass write. At its next start the daemon audits it and raises an
   **acknowledge** item in **Actions** for every administrator; acknowledging it is part
   of the job.

## 7. Step 4 — create the room and offer places

From here the farm is not involved; this is the VTC console at
`https://vtc-<name>.<zone>/admin/` (VTI `community-rooms.md`, *Run a room — the
console*). In short:

1. **Data rooms → Community rooms → Create**. Choose the tier (`open` or `attributed`;
   `private` is refused by the shipped `rooms` policy for community-owned rooms), give it
   a label, a description and tags. Approve the step-up in the wallet (or with your
   passkey). The VTA mints the room's DID on the `dids` daemon, founds the group with the
   VTC as owner, and the room appears in the list.
2. On the room's page, **Members → Offer** a place to a community member, choosing the
   rights (read, write, …). Each offer is a step-up too. The VTC re-resolves the member's
   and your own DID documents while checking the step-up, so an unreachable DID host
   turns a good step-up into the misleading refusal *holds no step-up factor*; check the
   `fs-<sid>-dids` pod (and, for members from other communities, their host) and retry.
3. The room's storage: a room is assigned the default `local` storage config on first
   open or first upload. **Data rooms → Storage** shows the seeded config; change the
   root only to a directory under `local_storage_bases`.

Who may do this: holders of `vtc.rooms.manage` (in `community-admin`'s ceiling). The
hosting-side `vtc.rooms.admin` (storage, limits, usage) is a different capability.

## 8. Accepting an offer as a member

Offers are pull-shaped: the community records the offer, and the member's own VTA
accepts it by minting a KeyPackage and joining from the Welcome. Nothing in the farm is
involved unless the member's VTA is itself a farm VTA. The three surfaces:

- the wallet extension's **Data rooms → Communities** lane for the identity signed in at
  this community (click *Allow* if the wallet has not yet been allowed to reach it);
- the member portal `https://vtc-<name>.<zone>/members/#/rooms`, *Offers from this
  community*, signed in with the wallet;
- `pnm rooms offers list` / `pnm rooms offers accept --vtc https://vtc-<name>.<zone>/v1
  --vtc-did <VTC DID> --member <member DID> --room <room DID>` against the VTA that holds
  the member's DID.

A member's VTA must be on a current `vta-service` image, farm-hosted or not, so that it
serves the room key tasks this VTC's version speaks.

## 9. Troubleshooting

| Symptom | Cause | Fix |
| --- | --- | --- |
| Config apply reports *did not pass startup validation* and a rollback | the daemon refused the new `config.toml` | read `startup_error` in the response (the card shows it); usually an unknown key under `[rooms.*]` or a relative path in `local_storage_bases`. The previous file is back; edit and re-apply |
| Config apply answers 409 | another maintenance window or an upgrade is running on this session | wait for it; one window at a time |
| Pod shows one restart with `Store(Locked)` in the previous container's log right after a `ctrl-k` | the replacement started before the old pod released the fjall lock | nothing, if the current container is Ready. Use scale 0/1 when the overlap matters |
| Room create: `noKeyHolder`, `DID not in ACL`, `… is not a persona you may act as`, `… does not carry the … capability` | the VTC's DID has no entry at the VTA, or one scoped to the wrong context, or a role without the four capabilities | §5, starting from `pnm -v <slug> acl get "$VTC"`. The context is `<vtc_name>`, not `default` |
| Room create: *holds no step-up factor* for an identity that has one | the VTC could not re-resolve a DID document while checking the step-up | `kubectl -n "$NS" get pod -l app=fs-dids`; `curl -s https://dids-<name>.<zone>/<vtc_name>-vtc/did.jsonl` for a 200; retry |
| Wallet: *… cannot be signed for a page*, or *unsupported version* | the wallet build and the VTC speak different versions of a task | update the wallet extension, or the VTC image, whichever is older |
| *Room files are off* card still shown after the apply | the `[rooms.files]` section did not land, or the daemon came back on the rolled-back file | re-open the editor: it reads the live file |
| Uploads fail with a storage error | the PVC is full | `kubectl -n "$NS" exec deploy/fs-$SID-vtc -- df -h /work/vtc`; expand the claim (§4) or lower `storage_capacity_bytes` |
| `vtc admin enrol-approver` Job: *the daemon is running* | the pod had not finished terminating when the Job started | wait for the pod to be gone, re-apply the Job |
