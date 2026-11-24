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
| Files in rooms | `[rooms.files]` | room on the volume, or a bigger volume |
| Groups | `[groups]` | VTA entry with `sign-document` (section 5) |
| Elections, and board ideas put to a vote | `[[voting.trusted_ballot_boxes]]` | a ballot box service somewhere (section 6) |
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

# ── Elections (only once you have a ballot box; see section 6) ──────────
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
- your own, on a host outside the session (VTI `docs/07-voting/README.md`). Its identity
  can be minted by the session's VTA.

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
| No ballot box offered when creating an election | `[[voting.trusted_ballot_boxes]]` is missing | section 6 |
| Election stays `pendingRegistration` | the ballot box is unreachable or does not allow this community | check the ballot box's allowed communities and its health |
| Logo not shown | an old **Logo URL** on another host and no stored logo | upload the logo in the **Logo** card |
| Landing page edit not showing | browser cache, or the file went to a different path | reload; list the directory with `kubectl exec … -- ls -la /work/vtc/landing` |
