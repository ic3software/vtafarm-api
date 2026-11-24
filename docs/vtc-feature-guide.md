# Turning on VTC features in a farm session

A guide for the administrator of a VTC that a `full_stack` VTA Farm session runs. It
lists every VTC feature that needs something beyond what the farm sets up, says what to
add, and gives one configuration block that turns most of them on in a single restart.

The features themselves are documented in the VTI repository under `docs/03-vtc/`. This
page covers what to add and where, on the farm.

## Contents

- [1. What the farm gives you](#1-what-the-farm-gives-you)
- [2. Who can do what](#2-who-can-do-what)
- [3. Features at a glance](#3-features-at-a-glance)
- [4. One configuration change for everything](#4-one-configuration-change-for-everything)
- [5. The VTC's entry at its VTA](#5-the-vtcs-entry-at-its-vta)
- [6. Feature notes](#6-feature-notes)
- [7. The community logo](#7-the-community-logo)
- [8. Your own landing page](#8-your-own-landing-page)
- [9. Colors and fonts: the theme](#9-colors-and-fonts-the-theme)
- [10. Settings you can change without a restart](#10-settings-you-can-change-without-a-restart)
- [11. Settings with working defaults](#11-settings-with-working-defaults)
- [12. Things not to add on the farm](#12-things-not-to-add-on-the-farm)
- [13. Troubleshooting](#13-troubleshooting)
- [14. Room files in an S3 bucket](#14-room-files-in-an-s3-bucket)
- [15. A ballot box for elections](#15-a-ballot-box-for-elections)
- [16. To do](#16-to-do)

---

## 1. What the farm gives you

The VTC runs as Deployment `fs-<sessionID>-vtc` in the namespace `vtafarm-user-<userID>`,
with one volume (PVC `fs-<sessionID>-vtc`, 200 Mi) mounted at `/work/vtc`. That volume is
the only place the VTC can write. It holds `config.toml` and the `data/` store. The VTC's
keys are in Vault, not on the volume.

The farm's setup writes a `config.toml` with these already in place:

| Setting | Value |
| --- | --- |
| `vta_did` | the session's own VTA |
| `vta_context` | `<vtc_name>` (the name you gave the VTC) |
| `public_url` | `https://vtc-<name>.<zone>` |
| `[messaging]` | the session's mediator, TSP and DIDComm |
| `[acl] single_admin_mode` | `true` |
| `[secrets]` | Vault, Kubernetes auth |
| `[registry]` | written only when the session has a trust registry |

The VTC's own DID is published on the session's DID host, which the VTA knows as the
hosting server `dids`.

Everything else in this guide is off or at its default until you act.

The farm's VTC image is built with the `voting` feature, so elections and boards need no
rebuild. It is not built with any cloud secret backend other than Vault.

## 2. Who can do what

| Task | Where | Who |
| --- | --- | --- |
| Edit `config.toml` | farm portal: session **Settings** → **Configuration** → **VTC** | session owner |
| Upgrade the VTC image | farm portal: **Versions** card | session owner |
| Change the VTC's entry at its VTA | `pnm` connected to the session's VTA | session owner (VTA super admin) |
| Profile, logo, theme, directory, groups, rooms, elections | VTC console at `https://vtc-<name>.<zone>/admin/` | VTC administrator |
| Put files on the volume (landing page) | `kubectl` in the session's namespace | farm operator |

Only the last row needs cluster access. A session owner without `kubectl` can do
everything in this guide except section 8, and has to ask a farm operator for that.

**What applying a configuration does.** The Configuration card checks that the text is
valid TOML under 192 KiB, stops the VTC, writes the file, and starts the VTC again. If
the VTC does not come back healthy, the farm restores the previous file and restarts on
it. So every configuration change is a short outage, and a mistake rolls back by itself.
That is the reason to make the changes in section 4 once, together.

## 3. Features at a glance

**Needs a configuration change (one restart for all of them):**

| Feature | Add to `config.toml` | Also needed |
| --- | --- | --- |
| Community data rooms | `[rooms.community]` | VTA entry (section 5); a step-up factor for the administrator |
| Files in rooms | `[rooms.files]` | room on the volume, a bigger volume, or an S3 bucket (section 14) |
| Groups | `[groups]` | VTA entry with `sign-document` (section 5) |
| Elections, and board ideas put to a vote | `[[voting.trusted_ballot_boxes]]` | a ballot box service (section 15) |
| Your own landing page | `[website] landing_dir` | files on the volume first (section 8) |
| City and country shown at wallet sign-in | `[geoip] database` | a database file on the volume |
| Git namespaces through a bridge | `[git_ns] bridges` | a bridge DID |
| Commit-signing grants by role | `[hooks.git-trust]` | a trust registry |
| swiyu or EUDI wallet evidence at join | `[oid4vp]` keys | see `oid4vp-verifier.md` |

**Needs no configuration at all (console only):**

- community profile, **logo** (section 7) and **theme** (section 9)
- member directory and its schema
- join criteria, policies, vetting
- boards (creating one; an idea that goes to a vote needs a ballot box)
- badges, notifications
- administrator roles, the action list, passkeys and approver devices
- trusted witnesses and where new identities are published (section 10)

## 4. One configuration change for everything

Open **Settings** → **Configuration** → **VTC**. The editor shows the live file. Add the
sections below, replacing `<vtc_name>` with the value already shown for `vta_context`.
If the file already has an empty `[rooms]` header, put the two `[rooms.*]` sections
under it and do not add a second `[rooms]`.

```toml
# ── Community data rooms ────────────────────────────────────────────────
[rooms.community]
context      = "<vtc_name>"   # same value as vta_context
webvh_server = "dids"         # publish each room's DID on the session's DID host

# ── Files in rooms ──────────────────────────────────────────────────────
[rooms.files]
blob_dir               = "/work/vtc/room-blobs"
local_storage_bases    = ["/work/vtc/room-storage"]
storage_capacity_bytes = 104857600      # 100 MiB; see the volume note below

# ── Groups ──────────────────────────────────────────────────────────────
[groups]
context      = "<vtc_name>"
webvh_server = "dids"

# ── Elections (only once you have a ballot box; see section 15) ─────────
# [[voting.trusted_ballot_boxes]]
# did           = "did:webvh:…"
# operator      = "Who runs the ballot box"
# same_operator = false

# ── Your own landing page (only after the files are on the volume; section 8) ──
# [website]
# landing_dir = "/work/vtc/landing"
```

Click **Validate**, tick the confirmation, then **Apply & restart**.

Rules that keep this safe:

- **Rooms, room files and groups can be added before their other prerequisites are
  met.** The VTC still starts. Until the VTA entry in section 5 exists, creating a room
  or a group is refused with a message naming what is missing.
- **`landing_dir` cannot.** If the directory is missing, has no `index.html`, or is
  world-writable, the VTC refuses to start and the farm rolls the whole change back,
  including the other sections. Leave it commented out until section 8 is done.
- **Key names are checked.** A misspelled key under `[rooms.*]`, `[groups]` or
  `[voting]` fails the start and rolls back.
- **TOML allows each table once.** If `[website]` or `[rooms]` is already in the file,
  add keys to the existing table.

**The volume is 200 Mi.** The store, the DID log and every uploaded room file share it,
and the VTC does not watch the free space. Either keep `storage_capacity_bytes` well
under what is free, or have a farm operator grow the claim:

```bash
kubectl -n "$NS" patch pvc "fs-$SID-vtc" -p '{"spec":{"resources":{"requests":{"storage":"2Gi"}}}}'
```

## 5. The VTC's entry at its VTA

Rooms and groups get their identities and credentials from the session's VTA, which acts
on the community's behalf. For that, the VTC's own DID needs an entry at the VTA. The
farm's setup does not create one.

This is an online change. Nothing restarts.

```bash
VTC="did:webvh:<scid>:dids-<name>.<zone>:<vtc_name>-vtc"    # the session's "VTC DID" output
pnm -v <slug> acl get "$VTC"          # expect: no entry
pnm -v <slug> acl create --did "$VTC" --role initiator --contexts <vtc_name> \
    --capabilities key-mint,credential-write,vault-write,room-open,sign-document \
    --label "community (rooms and groups)"
```

| Capability | Needed for |
| --- | --- |
| `key-mint` | minting each room's and each group's DID |
| `credential-write`, `vault-write`, `room-open` | community rooms |
| `sign-document` | groups (the community's authority credential to each group) |

If `acl get` finds an entry already, update it. `--capabilities` replaces the whole
list, so restate everything the entry should keep:

```bash
pnm -v <slug> acl update "$VTC" --contexts <vtc_name> \
    --capabilities key-mint,credential-write,vault-write,room-open,sign-document
```

The context is `<vtc_name>`, not `default`.

## 6. Feature notes

### Community data rooms

After sections 4 and 5: console → **Data rooms** → **Community rooms** → **Create**.
Creating a room and offering a place in it each ask for a step-up, which you approve
with your passkey or your wallet's approver device. Most farm administrators have one
from claiming the install link. If the console says *holds no step-up factor*, enroll one
from **My passkeys**, or have another of your administrator identities send an approver
invite from **Members**.

Full procedure, including the offline route: [`vtc-data-rooms.md`](vtc-data-rooms.md),
and `community-rooms.md` in VTI.

### Files in rooms

On as soon as `[rooms.files]` is in the file. The console's *Room files are off* card
disappears. The farm's volume backup covers the files; a VTC backup export carries only
the index of files, never their bytes.

### Groups

After sections 4 and 5: console → **Groups** → create. A group can be bound to a
community room so that its members are offered a place there. Binding a room asks for a
step-up.

### Elections and boards

The VTC is the registrar. Ballots go to a separate **ballot box** service
(`vti-voting-service`), which the farm does not run for you. You need one of:

- a ballot box someone else operates, whose DID they give you, or
- your own, on a host outside the session. Section 15 is the procedure.

Then add the `[[voting.trusted_ballot_boxes]]` entry from section 4 and apply. `operator`
and `same_operator` are shown to every voter before they vote, so state them truthfully:
`same_operator = true` if whoever runs this VTC also runs the ballot box. On the ballot
box's side, this VTC's DID has to be in its list of allowed communities.

Changing the list of ballot boxes is always a configuration edit and a restart.

Boards work without a ballot box. Accepting an idea into a vote needs one.

### Sign-in location (GeoIP)

Optional. Put a MaxMind-format city database (`.mmdb`, for example DB-IP "IP to City
Lite") on the volume, then:

```toml
[geoip]
database = "/work/vtc/geoip/city.mmdb"
```

A missing file is a warning, not a failed start. Replacing the file later needs no
restart. Getting the file onto the volume needs a farm operator.

### Trust registry

Chosen when the session is created; the farm writes `[registry]` itself. Do not add it by
hand.

## 7. The community logo

The logo needs no configuration and no directory. Earlier VTC versions could only show a
logo served from the VTC's own address, and on the farm the only way to do that was to
export the member portal onto the volume and set `[admin_ui] members_dir`. That
workaround is no longer needed. If your `config.toml` still has `members_dir` for that
reason, remove it: the exported portal is a frozen copy that stops following upgrades.

To set the logo:

1. Sign in to the console as an administrator and open **Community profile**.
2. In the **Logo** card, **Choose image** (PNG, JPEG, WebP, or an SVG, which the browser
   converts to PNG before sending).
3. **Save logo**.

The VTC stores the image in its own database on the volume and serves it at
`/v1/community/logo`. It then appears in the console, the member portal, both sign-in
pages and the built-in landing page.

- It is included in VTC backups.
- It is not carried by a configuration export. After rebuilding a VTC from an exported
  configuration, upload it again.
- The older **Logo URL** field still exists. The pages only draw it when the address is
  on the VTC's own host, and the stored logo wins when both are set.

If the **Logo** card is missing, the VTC image predates the feature; upgrade from the
**Versions** card.

## 8. Your own landing page

Out of the box, `https://vtc-<name>.<zone>/` shows the landing page built into the VTC.
It already shows your community's name, description and stored logo, and follows the
theme's light and dark choice. Many communities need nothing more.

To replace it with your own page, the VTC serves a directory on its volume. This is the
one task that needs a farm operator with `kubectl`.

```bash
NS=vtafarm-user-<userID>; SID=<sessionID>

# 1. Write the built-in page to the volume, as a starting point.
kubectl -n "$NS" exec deploy/fs-$SID-vtc -- vtc website export /work/vtc/landing

# 2. Copy it out, edit it locally, and copy files back one at a time.
kubectl -n "$NS" exec deploy/fs-$SID-vtc -- cat /work/vtc/landing/index.html > index.html
kubectl -n "$NS" exec -i deploy/fs-$SID-vtc -- sh -c 'cat > /work/vtc/landing/index.html' < index.html
kubectl -n "$NS" exec -i deploy/fs-$SID-vtc -- sh -c 'cat > /work/vtc/landing/hero.png'   < hero.png
```

3. Only now add the setting in the Configuration card and apply:

   ```toml
   [website]
   landing_dir = "/work/vtc/landing"
   ```

After that one restart, the directory is read on every request. Later edits to files in
it show on the next page load, with no restart and no configuration change.

Rules for the page:

- `index.html` must exist. Neither it nor the directory may be world-writable.
- `vtc website export` refuses a directory that already has files in it.
- Keep scripts and styles in files, not inline; the VTC's content security policy blocks
  inline ones. Images must be files in the directory (or `data:` URIs).
- An unknown path serves `index.html`. Hidden files and executables are never served.
- Keep a link to `/members/` so members can find the portal.
- To show the stored logo on your own page, use `<img src="/v1/community/logo">`.
- The directory is a copy. A VTC upgrade does not update it, so improvements to the
  built-in page do not reach you.
- Anyone who can write the directory can run scripts in visitors' browsers on the VTC's
  address. Treat write access to it like access to the VTC itself.

Do not use `[website] root_dir` on the farm. It requires the website to have a host name
of its own, which a farm session does not have, and the VTC refuses to start.

## 9. Colors and fonts: the theme

Console → **Community profile** → **Theme**. Start from a built-in theme or upload one
stylesheet (32 KB at most), preview it on the console and the member portal, then **Save
theme**. It applies to the console and the member portal for everyone. No configuration,
no restart, and it is included in backups.

A theme can set colors, gradients, borders, font families and weights. It cannot load
files, so it cannot bring its own font files or images, and it cannot move or hide
anything. Approval and step-up dialogs always keep the standard look.

Serving a fully customized console or portal from a directory (`[admin_ui] mode =
"directory"`, `dir`, `members_dir`) is possible on the volume the same way as section 8,
but the copy stops following upgrades. Prefer the theme.

## 10. Settings you can change without a restart

By an administrator with `vtc.config.admin`, through `config/patch` (`cnm`, or an
assistant connected through `vtc-mcp`). The console has cards for some of them: the
session timeout, the trusted witnesses, and on the Groups page where identities are
published and how they are presented.

| Key | What it does |
| --- | --- |
| `log.level` | log detail |
| `auth.admin_idle_timeout` | console idle sign-out |
| `acl.action_lifetime`, `acl.action_max_open`, `acl.action_max_open_per_requester`, `acl.action_decline_cooldown`, `acl.removal_cooling_off` | the action list's timers and limits |
| `acl.unrestricted_admin_consent_threshold` | how many other administrators must consent |
| `acl.consent_request_push` | push approval requests to approvers' devices |
| `witnesses.trusted` | whose witness credentials count as evidence |
| `dids.webvh_server` | where new room and group identities are published (`dids`, or `local`) |
| `dids.default_did_method`, `dids.scid_also_known_as` | how new identities are presented |

`[acl] single_admin_mode` is not in this list on purpose. It can only be changed in
`config.toml`. Turn it off there when a second person becomes an administrator.

## 11. Settings with working defaults

These sections exist only for tuning. Leave them out unless you have a reason:

`[directory]` (default listing, facet threshold, rate limits), `[boards]` (tombstone
retention), `[join_requests]` (retention), `[audit_checkpoints]`, `[did_cache]`,
`[renewal]`, `[rooms.rate_limits]`, `[rooms] refuse_rewrites_by_others`, the limits
inside `[rooms.files]`, and the session and size limits in `[oid4vp]`.

## 12. Things not to add on the farm

| Setting | Why not |
| --- | --- |
| `[website] root_dir` | needs its own host name; the VTC will not start |
| `[routing]` hosts, `[cors]`, `[server]` | the farm's ingress decides these |
| `[secrets]` changes | the keys are in Vault; changing this locks the VTC out of them |
| `[rooms.files.auth] ambient` / `sealed` | puts storage credentials on a shared platform's pod |
| `[admin_ui] rp_id` | passkeys are bound to the VTC's address; changing it orphans them |
| `vta_did`, `vta_context`, `vtc_did`, `public_url`, `[messaging]` | written by setup; the rest of the session depends on them |

## 13. Troubleshooting

| Symptom | Cause | Fix |
| --- | --- | --- |
| Apply reports a failed start and a rollback | the VTC refused the file | read the reason shown; usually a misspelled key, a duplicated table, or a `landing_dir` that is not ready |
| Apply answers 409 | another change or an upgrade is running on the session | wait and retry |
| Create a room or group: `noKeyHolder` | the section is missing from `config.toml` | section 4 |
| Create a room or group: `keyHolderRefused`, *DID not in ACL*, *does not carry the … capability* | the VTC's entry at the VTA is missing, in the wrong context, or lacks a capability | section 5 |
| *holds no step-up factor* | the administrator has no passkey or approver device, or a DID host was unreachable during the check | enroll a factor; check the session's `dids` component and retry |
| *Room files are off* still shown | `[rooms.files]` did not land, or the change rolled back | reopen the editor; it shows the live file |
| Uploads fail with a storage error | the volume is full | grow the claim or lower `storage_capacity_bytes` |
| No ballot box offered when creating an election | `[[voting.trusted_ballot_boxes]]` is missing | section 15 |
| Election stays `pendingRegistration` | the ballot box is unreachable or does not allow this community | check the ballot box's allowed communities and its health |
| Logo not shown | an old **Logo URL** on another host and no stored logo | upload the logo in the **Logo** card |
| Landing page edit not showing | browser cache, or the file went to a different path | reload; list the directory with `kubectl exec … -- ls -la /work/vtc/landing` |

## 14. Room files in an S3 bucket

The volume is small. For anything beyond light use, send room files to an S3-compatible
bucket (AWS S3, Cloudflare R2, Backblaze B2, MinIO). The session's VTA holds the bucket's
key and signs one short-lived request per file. The VTC never holds a storage credential,
and file bytes go straight between the member and the bucket.

Status of this section: the steps are taken from VTI's `external-accounts.md`,
`room-storage.md` and `data-rooms-quickstart.md` §10, which ran against a local test
bucket. **None of it has been run on a farm session.** Items marked *test* are the ones
most likely to need adjusting.

**Before you start:** sections 4 and 5 done (`[rooms.files]` must be present; the bucket
replaces where files go, not the switch that allows them), a bucket, and the right to
create an access key for it.

### Step 1: let the VTC use external accounts

Add `external-auth-use` to the VTC's entry at the VTA. `--capabilities` replaces the
list, so restate all of it:

```bash
pnm -v <slug> acl update "$VTC" --contexts <vtc_name> \
    --capabilities key-mint,credential-write,vault-write,room-open,sign-document,external-auth-use
```

### Step 2: the account at the VTA

```bash
# The account. Settings never carry the secret.
# AWS S3: leave out "endpoint" and "pathStyle" and use the real region.
# R2, B2, MinIO: keep "endpoint", and "pathStyle" where the store needs it.
pnm -v <slug> external create rooms-bucket --context <vtc_name> --label "Rooms bucket" \
    --settings '{"model":"s3-static-presign","endpoint":"https://<acct>.r2.cloudflarestorage.com",
                 "region":"auto","bucket":"<bucket>","pathStyle":true,"accessKeyId":"<key id>"}'

# Who may use it and how far. Do this before the secret.
pnm -v <slug> external bind rooms-bucket --context <vtc_name> --consumer "$VTC" \
    --prefix rooms/ --action put --action get --action delete --max-ttl 900 --rate 120

# Prints what to set up at the provider: the access key's policy, a CORS rule
# and a lifecycle rule.
pnm -v <slug> external setup rooms-bucket --context <vtc_name>
```

At the provider, create an access key holding exactly the printed policy, and apply the
printed lifecycle rule and CORS rule. In the CORS rule set `AllowedOrigins` to the
address members load the portal from, `https://vtc-<name>.<zone>`. Without it, uploads
from a browser fail while `pnm` uploads work.

```bash
# The secret half: typed without echo, sealed, never shown again.
pnm -v <slug> external secret-set rooms-bucket --context <vtc_name>

# Prove it. Expect "ok": true and "complete": true.
pnm -v <slug> external probe rooms-bucket --context <vtc_name>
```

- *test:* that the probe completes. The quickstart notes the probe stops early with
  `complete: false` unless `probePrefix` is set in the settings before anything is bound.
  If that happens, add `"probePrefix":"probe/"` to the settings and probe again.
- *test:* that the farm's VTA image serves `external/*`. The code is compiled into every
  `vta-service` build, so it should.

### Step 3: the storage configuration in the console

Console → **Data rooms** → **Storage** → **New storage**. Choose `s3` with a VTA account
and enter the context `<vtc_name>`, the account `rooms-bucket`, the bucket, the region,
and the endpoint and path-style setting if you used them in step 2. Approve the step-up.
In single-administrator mode it applies at once. The VTC probes the bucket through the
VTA; the configuration's page should show the last probe as successful.

### Step 4: point rooms at it

On a room's page, set its storage to the new configuration (step-up again). New uploads
go to the bucket. Files already in the room stay where they are until you use **Move
existing files**, which copies them in the background.

- *test:* whether a newly created room can start on the bucket, or always starts on the
  local default and has to be reassigned. The docs say a room gets the default `local`
  configuration on first open or first upload. I found no setting for a different
  default.
- *test:* upload and download from the wallet and the member portal, not just `pnm`.
  This is where a wrong CORS rule shows.

### What to know

- **Private rooms** go through the VTC by default, not straight to the bucket, so that
  the storage provider does not see readers' network addresses.
  `[rooms.files] direct_transfer = "all"` changes that; `"off"` sends everything through
  the VTC.
- **Backups.** The bucket is yours to back up. A VTA backup carries the account and its
  bindings but **not the secret**: after a VTA restore, run `secret-set` and `probe`
  again.
- **Kill switch.** `pnm -v <slug> external suspend rooms-bucket --context <vtc_name>`
  stops all access at once; `resume` restores it.
- You can now lower or remove `storage_capacity_bytes`, which only limits what the VTC
  itself stores.

## 15. A ballot box for elections

The VTC decides who may vote and hands each voter a ticket. Ballots go to a separate
service, the **ballot box** (`vti-voting-service`), so that neither side alone can link
a voter to a ballot. The farm does not run one. This section stands one up on a host of
your own and connects it to the session.

Status of this section: taken from VTI's `docs/07-voting/README.md` and from one ballot
box set up this way for a farm-hosted VTC in November 2026. The service's own guide says
its ballot cryptography is unaudited: fine for polls and surveys; have it reviewed before
a binding election.

If the same person or organization runs the VTC and the ballot box, the separation is
weaker, and voters are told so (`same_operator = true`). For a vote that matters, have
someone independent run the ballot box.

### What you need

- A host outside the session with a public HTTPS name, for example
  `ballots.example.org`, and a reverse proxy that terminates TLS.
- The `vti-voting-service` binary. *test:* the farm's build pipeline does not publish
  one as far as I know; build it from the VTI workspace
  (`cargo build --release -p vti-voting-service`) on a build machine and copy it over.
- `pnm` connected to the session's VTA.
- The session's VTA DID, mediator DID and VTC DID, from the session's outputs.

### Step 1: mint a setup key

On the ballot box host:

```sh
vti-voting-service setup --setup-key-out /etc/vti-voting/setup-key.json   # --context voting
```

It prints a `did:key` and the grant to run next.

### Step 2: grant it at the session's VTA

```sh
pnm -v <slug> contexts create --id voting --name "Voting service" \
    --admin-did <the did:key from step 1> --admin-expires 1h --admin-handoff
```

### Step 3: provision the identity

```toml
# /etc/vti-voting/voting-setup.toml
config_path    = "/etc/vti-voting/config.toml"
vta_did        = "<the session's VTA DID>"
context        = "voting"
setup_key_file = "/etc/vti-voting/setup-key.json"
mediator_did   = "<the session's mediator DID>"
https_url      = "https://ballots.example.org"
webvh_server   = "dids"                  # the session's DID host, as registered at the VTA
data_dir       = "/var/lib/vti-voting"
listen         = "127.0.0.1:8740"

[secrets]
backend = "encrypted-file"
[secrets.encrypted_file]
kek = { source = "passphrase", file = "/etc/vti-voting/kek-passphrase" }
```

```sh
vti-voting-service setup --from /etc/vti-voting/voting-setup.toml   # prints ballot_box_did=…
```

- *test:* the exact `[secrets]` spelling. The service's guide shows `backend =
  "keyring"`, but a plain build of the service had no keyring backend, only the
  encrypted file and plaintext ones. The encrypted file with a random passphrase in an
  owner-only file is what worked. If setup rejects the keys above, its error names the
  accepted ones.
- The ballot box's DID is published on the session's `dids` host, so the session has to
  be up for the ballot box to be reachable.

### Step 4: allow this community

Setup writes an empty `[communities]` table into `config.toml`. Edit that table; do not
add a second one, which is a TOML error.

```toml
[communities]
allowed = ["<the session's VTC DID>"]
```

### Step 5: run it behind the proxy

```sh
vti-voting-service run --config /etc/vti-voting/config.toml
curl -fsS http://127.0.0.1:8740/health/ready    # 200 and "messaging": "connected"
```

Run it under whatever supervises services on that host. In the proxy, forward
`https://ballots.example.org` to `127.0.0.1:8740`, cap request bodies at about 1 MB, and
rate-limit per source address: voters cast anonymously, and the service does neither
itself. Keep `/health*` reachable only locally. Back up `data_dir`; it is the record of
every election.

### Step 6: trust it at the VTC

In the farm portal's Configuration card, add and apply:

```toml
[[voting.trusted_ballot_boxes]]
did           = "<ballot_box_did from step 3>"
operator      = "<who runs it, as voters should read it>"
same_operator = true      # false if someone independent runs it
```

### Step 7: a first poll

Console → **Elections** → **New election**. Choose the ballot box, write a question, set
voting to open a few minutes ahead so the registration lands first, and create it. The
election should move to *registered*. Have a member take a ticket and vote from their
wallet, then close and certify from the console.

- *test:* the whole of this step on a farm session with current images.
- If an election stays `pendingRegistration`, check `/health/ready` on the ballot box
  and that the VTC's DID is in `allowed`.
- If a wallet reports an unsupported version when opening the election, update the
  wallet build.
- The step 2 grant lasts an hour. Setup prints the `pnm acl delete` that ends it sooner.

## 16. To do

Not yet covered by this guide. Each needs a procedure, a decision, or a check.

- [ ] **Test sections 4, 5, 8, 14 and 15 on a live farm session.** Nothing here has been
      run end to end on the farm. Groups (`sign-document` on the VTA entry) and `vtc
      website export` inside a farm pod are the least certain.
- [ ] **Wallet sign-in link host.** The member portal's sign-in link and QR code point at
      `link.trustoverip.org`, which had no DNS record on 2026-11-23. Members can paste
      the link into the wallet, but tapping it fails. `[admin_ui] sign_in_link_host`
      changes the host; it must be a public name off the portal's own domain that
      wallets recognize. Decide what farm VTCs should use.
- [ ] **A second administrator.** The farm installs single-administrator mode. Write the
      steps for adding another person: the invite, their approver enrollment, then
      turning `[acl] single_admin_mode` off in the Configuration card.
- [ ] **Git namespaces and commit-signing grants.** Listed in section 3 only
      (`[git_ns] bridges`, `[hooks.git-trust]`). No procedure.
- [ ] **Wallet credentials at join (swiyu, EUDI).** Listed in section 3 only. It needs an
      offline `vtc oid4vp install`, which on the farm is a Job on the volume, like the
      approver enrollment in `vtc-data-rooms.md`.
- [ ] **Networks, vetting, witnesses, notifications.** No required configuration was
      found beyond the trusted-witness list, but their external prerequisites (a network
      to join, a witness service) have not been checked. Confirm before calling them
      console-only.
- [ ] **Backup and restore.** Write the restore procedure. Known gaps to cover: a VTC
      export omits room file bytes and the logo; a VTA backup omits external account
      secrets; the ballot box's `data_dir` is separate.
- [ ] **Custom domains.** Passkeys are bound to the VTC's address. Moving a session to a
      custom domain after administrators have enrolled passkeys would orphan them. Add a
      warning, or a migration procedure.
- [ ] **Files on the volume without `kubectl`.** The landing page and the GeoIP database
      both need cluster access. If session owners should manage these themselves, the
      farm needs a file upload feature.
- [ ] **A published ballot box binary or image.** So section 15 does not start with a
      build from source. Possibly a farm-hosted ballot box, run by someone other than
      the session owner.
- [ ] **A default storage configuration.** Find out whether new rooms can start on the
      S3 configuration (section 14, step 4).
