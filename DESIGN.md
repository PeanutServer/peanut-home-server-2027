# Peanut Home Server 2027 - DESIGN

Living design doc. Decisions recorded here with dates; STATUS.md tracks state.

## D1 - Stack (2026-12-27, proposed, veto-able)

- **Go**, single static binary (`peanutd`), no runtime dependency.
  Rationale: "any stock Ubuntu server" constraint + years-long daemon +
  small footprint. No Python/Node runtime to version-manage on client machines
  of unknown state. (Alternative: Python 3 - user's existing stack; rejected
  for now because client connectors in later phases run on machines we do
  not control, and Go cross-compiles to win/linux/darwin for one toolchain.)
- Ubuntu 22.04+ (LTS) as the supported server base; systemd unit;
  dedicated `peanut` user; config in `/etc/peanut/peanut.toml`.
- Control plane (dashboard, Phase 6) = thin web UI served BY peanutd
  (single port, no separate server process).

## D2 - Storage foundation layout (Phase 1)

Storage independence principle: the engine only needs POSIX dirs + SQLite.
ZFS/LVM/btrfs are optional underneath, never required.

```
/etc/peanut/peanut.toml          # config: data disks, retention, API
/var/lib/peanut/
  meta.sqlite                    # index DB: objects, files, machines, jobs
  store/
    objects/ab/cdabcdef...       # content-addressed blobs (sha256, 2-level fanout)
    meta/...                     # object metadata (size, type, refs)
  work/                          # scratch for dedup/restore, wiped on start
/opt/peanut/peanutd              # the binary
```

- Dedup objects are CONTENT-ADDRESSED by sha256 -> global dedup is free:
  same bytes from any machine = same object id = one on-disk copy.
  Household-wide sharing is the default, per-machine opt-out later (Phase 7).
- Object size: 4 MiB fixed (Phase 3 tunes to 1-64 MiB variable; 4 MiB
  balances metadata overhead vs. dedup hit rate for desktop data).
- meta.sqlite schema (Phase 1 minimum): objects(id, size, created),
  files(id, machine, path, mtime, size, object_list), machines(id, name, os).
- Multi-disk: Phase 1 supports ONE data pool (chosen at install, must fit
  the store); object placement across N disks is a Phase 1 extension if
  the machine has >1 candidate disk (hash-sharded object dirs per disk).
  No RAID in the engine - the admin's choice underneath is allowed
  but not assumed. **Pool substrate (user Phase-1 item 3): ZFS recommended
  default** (checksums + snapshots = free store integrity, ideal for a
  backup target; `zfs create rpool/peanut`), LVM fallback for machines
  without the zfs kernel module. The engine only sees a mounted
  POSIX directory either way (principle 2 preserved: ZFS/LVM are storage
  backends, not the backup format).

## D3 - Install (Phase 1 deliverable)

`install.sh` on any stock Ubuntu server:
1. install binary + service unit + create dirs (chown peanut),
2. write /etc/peanut/peanut.toml (first run only; re-run keeps it),
3. init meta.sqlite, run `peanutd --check` (mounts, disk free, sha256 selftest),
4. print a completion banner: detected primary IPv4 + https://<IP>:9465 +
   a pointer to the one-time web wizard.
Storage pool is NOT chosen at install (user decision 2026-12-31): the web
wizard requires it on first sign-in (any POSIX path - storage
independence). A plain-HTTP :80 listener redirects http://<ip> to the
TLS dashboard so typing the bare address works.
Idempotent: re-run upgrades the binary, never touches the store.

## D5 - Interfaces (2026-12-27, user question: CLI menus vs desktop GUI)

Target = Ubuntu Server (headless, no X by default) -> NO desktop GUI as a
server dependency. Three layers, all served by the same binary:

1. **`peanut` CLI (flag-style)** - the atom. Deterministic, scriptable,
   used by systemd timers, install.sh, cron, and the connectors themselves.
   Every action is a subcommand: `peanut health`, `peanut machines`,
   `peanut backup start <machine>`, `peanut restore <machine> --target ...`,
   `peanut objects verify`, `peanut config export`.
2. **TUI (terminal menus)** - `peanut` with no args (or `peanut tui`) opens
   an interactive menu app (Go bubbletea): dashboard page (health, capacity,
   jobs), machines page (start/stop backup, view files), restore wizard,
   settings. Runs over SSH - the natural admin surface for a headless box.
   Zero extra packages (bubbletea is in-process, no ncurses dependency
   required; degrades to CLI on dumb terminals).
3. **Web dashboard (Phase 6)** - full mouse GUI, served BY peanutd on
   :9465. Admins on any device in the household (phone, laptop) get the
   rich UI without installing anything; TUI stays for SSH/ops work.

Why NOT a desktop GUI installed on the server: forces X11/Wayland + GUI
toolkit on a headless box (dependency creep, contradicts "any stock Ubuntu
server"), and the household admin surface is the browser anyway.
## D6 - Locked architectural principles (2026-12-27, user-locked)

1. **Global deduplication** - one copy of identical data across the whole
   household, not one copy per machine. Enforced by content addressing:
   same bytes from any machine = same sha256 object id = one on-disk copy.
   Proof: store tests (dedup/verify) + live e2e (two machines, one copy).
2. **Storage independence** - the store location may be ANY POSIX path:
   a local disk or folder, a shared SMB drive, a USB stick (ext/NTFS/
   FAT32), or a shared VM folder (VirtualBox/VMware). The engine never
   opens a block device. `internal/fsinfo` detects the mount (longest
   match in /proc/mounts, statfs magic fallback), picks the SQLite
   journal mode (WAL on local disks, rollback journal on network/FUSE
   mounts where POSIX locking is less reliable), and surfaces
   `store_fs` / `store_mountpoint` / `journal_mode` + warnings in
   /api/health. Machine-checked: TestStorageIndependence... forbids
   backend names outside internal/fsinfo (config override:
   `sqlite_journal_mode`). ZFS/LVM are one more allowed substrate,
   never a requirement.
3. **Recovery independence** - the server can restore a machine with no
   internet, no cloud, and no working copy of the original OS: LAN
   HTTP(S) only, self-signed CA pinned at enroll (D4 - no public CA
   needed, no internet needed), recovery bundle self-contained (Phase 5).
   Requirement locked now; the restore endpoint proves it next.

## D7 - Backup model: client-primary schedule, Shell fallback (2026-12-29, user)

The backup/restore path rides the content-addressed object store (D6.1):
a nut PUTs each changed file's bytes, keyed by sha256 (dedup on the
Shell side, one copy per unique blob); restore GETs by id. Endpoints:
PUT/GET /api/files/{machine}/{id} (and a manifest of a machine's files
for listing/restore).

**Scheduling is client-primary.** The nut owns its backup clock - it
runs its own backup on a schedule (its local time) and reports its window
to the Shell ("I am scheduled for a backup at 10am"). This keeps the
schedule where the clock that runs it lives, and works for nuts on
different timezones / a nut that is only on at certain hours.

**The Shell is the fallback.** The Shell keeps each nut's schedule. A 30s monitor checks each scheduled
nut; if no fresh backup has arrived by window + OverdueGrace (5 min,
headroom for clock skew and a slow backup), the Shell broadcasts a
nudge: a beacon frame with
kind "backup", the nut name, and a nonce (beacon D7). The nut's
`peanut watch` listener catches the nudge for itself and runs a backup.
The nonce makes the nudge idempotent (a retransmit or a second missed
tick is not a second backup). The nudge is a one-way LAN poke - it needs
no open TCP connection to the nut, so a nut behind NAT still gets it.

**Storage pool is user-set, blank by default.** The Shell's pool may be
ANY POSIX path (D6.2): a local folder, a mapped network drive, a USB
pool, or a VM shared folder. It is empty until the user picks one in the
wizard; a peanut folder icon marks the pool in the UI (cosmetic). No
implicit default pool.

## D4 - Ports/protocol (Phase 1)

- 9465/tcp: HTTP(S) API + dashboard (bind 0.0.0.0).
- 80/tcp: plain-HTTP redirect to https://<host>:9465 (config
  redirect_addr, default ":80", "none"/"off" disables). Best-effort bind:
  logged, never fatal - the dashboard keeps serving :9465 regardless.
- Phase 2 connector speaks the same API over HTTPS/JSON; auth = per-machine
  token (generated at enroll). **TLS in v1** (user Phase-1 item 6):
  self-signed server cert, connectors pin the CA via the enroll token
  (no public CA, no internet needed - fits recovery independence).


### D8 - Multi-user accounts + moderation (locked in 2026-12-29)

Today there is ONE admin (a single username + PBKDF2 hash in `config.toml`,
set at setup) and N self-enrolled nuts (a 16-byte bearer token each). There
is no "user" tier, no link between a person and their nuts, no way for the
admin to edit or delete a user or a nut, and `GET /api/machines` is
effectively public. So the admin can't moderate, and a nut's identity is a
guessable name (see D9).

Model:
- A `users` table replaces the single config admin. Roles: `admin` and
  `user`. On first run, the existing `config.AdminUser` is migrated into the
  first `admin` row (so an upgrade keeps the login working).
- Each nut belongs to a user: `machines` gains an `owner` column (a user id).
  One user may own many nuts (a household: one person, several machines).
- Login checks the `users` table (any role) and issues a per-user session
  token that carries the user's role. Auth tiers become three, not two:
  `authAdmin` (role admin), `authUser` (any logged-in user), and `authNut`
  (a nut's credential). The old binary "admin-or-nut" check is split so a
  normal user can manage their own nuts without admin power.
- Moderation is admin-gated:
  - users: `GET /api/users`, `POST /api/users`, `PATCH /api/users/{id}`
    (rename / reset password / change role), `DELETE /api/users/{id}`.
  - nuts: `GET /api/machines` (now gated, no longer public),
    `PATCH /api/machines/{id}` (rename / re-assign owner),
    `DELETE /api/machines/{id}`.
- Cascade on delete (this is what makes moderation safe):
  - Delete a user -> delete their nuts -> delete each nut's file-index rows
    -> garbage-collect any object no remaining file references.
  - Delete a nut -> delete its file-index rows -> GC. A chunk that ANOTHER
    nut still references is kept, so deleting one nut never nukes shared
    data.
- Garbage collection: a new `store.GC()` refcounts every object via the
  `files.objects` lists and deletes object rows + pool files that no file
  references. Because objects are currently never deleted, GC is
  load-bearing for cascade, not an optimization.

Schema (new / changed):
```
users(id TEXT PK, username TEXT UNIQUE NOT NULL, passhash TEXT NOT NULL,
      role TEXT NOT NULL, created INTEGER NOT NULL)
machines: + owner TEXT   -- the user id this nut belongs to
```

Password policy (user decision 2026-12-31): product passwords must be
>= 12 characters, mixed case, and contain at least one letter and one
digit (symbols allowed). The default admin login is "Admin" (case
sensitive). Enforced by internal/auth (pw_reason) at install, web setup,
and password reset.

### D9 - Nut auth (mTLS) + at-rest encryption + login gate (locked in 2026-12-29)

The threat (user): a hacker on the LAN "restores" a nut to reach the
plaintext backups, then protects the clients and their data. Today that is
easy: a nut's id is `sha256(name)`, enroll is open, the nut holds a static
16-byte bearer token, and objects are written to the pool **plaintext**.
So an intruder who knows a nut's name can `enroll` under that name (same
id, fresh token), then `restore` its files.

Fix = two layers, with mTLS as the backbone.

1. Per-nut mTLS client certificates. `EnsureCerts` already mints the Shell
   CA; extend it to issue **each nut its own client certificate** at enroll
   (CN = nut name). The nut keeps the private key (OS keychain / protected
   file); it never crosses the wire. The server TLS config moves from
   one-way to mutual: `ClientAuth = RequireAndVerifyClientCert`,
   `ClientCAs` = the Shell CA pool. The backup / restore / object endpoints
   then require a valid client certificate, and the machine is resolved
   from the cert (not from a name the client types). This also gates
   `/api/login` and the admin endpoints - a random LAN bot can't even
   attempt a login without a Shell-signed cert. The static bearer token
   becomes a short-lived convenience session minted after cert auth; the
   cert is authoritative. Revoking a nut = dropping its cert from the valid
   set (ties into D8 cascade delete).
2. At-rest encryption ("secure format"). Objects are stored as
   **AES-256-GCM** ciphertext (stdlib-only, no new dependency) under a
   master key. The object **id stays `SHA-256(plaintext)`**, so global
   dedup is preserved, and AEAD gives tamper-detection. On-disk frame =
   4-byte magic + 12-byte random nonce + ciphertext + 16-byte GCM tag; a
   pre-encryption object (no magic) is read as legacy plaintext, so an
   upgrade loses no data. Master key = 32 random bytes in a `0600` file in
   the **data dir** (home), NOT the pool - so a stolen pool drive is
   protected even though the index is local.

Login gate (anti-hacking): `/api/login` requires a client cert (above) AND
applies per-IP rate-limit + lockout (N failures -> backoff, then lock).
Optional TOTP as a follow-up.

Locked-in forks (user's recommendations, 2026-12-29):
1. Master key: admin-held key file. (Not zero-knowledge per-nut keys -
   those would break cross-nut dedup and need a recovery key. Kept as a
   future option.)
2. Cert lifetime: long-lived for now (rotation / revocation = follow-up).
3. Enroll: kept open for keygen - the client cert is the real gate now, so
   open enroll no longer lets a bot read data.
   **Amended 2026-12-29 (hole found and closed):** open enroll alone
   re-opened the very hole D9 exists to close - an intruder who knows a
   nut's name re-enrolls under it and mints a fresh cert/token for that
   machine id, then reads the backups. Re-enrolling an EXISTING name now
   requires its current bearer token (constant-time compare; 403 without
   it, and rejected attempts rotate nothing). New names still enroll
   freely; a machine with an empty (legacy pre-token) token enrolls freely
   and is adopted into the token world. When layer-1 certs land, the same
   gate applies: issuing a cert for an existing name requires the token.
   Implemented + tested (TestEnrollReEnrollGate) 2026-12-29.
4. Login gate: mTLS + rate-limit/lockout; TOTP optional.

**PKCS#12 writer facts (empirically verified 2026-12-30 - structure +
crypto).** The admin browser cert download (d9-pairing) is a PKCS#12
file; internal/p12 must produce bytes that openssl AND the browser
read. Verified with a stdlib probe against openssl-3.5.7 exports
(refs: ref2.p12 = SHA-256 MAC, legacy3des.p12 = SHA-1 MAC, h.p12 =
fresh plain export from the current key/cert; definitive probe:
/opt/data/cache/scratch/p12probe6.go - dumps the full ASN.1 tree,
verifies the MAC, decrypts both bags; regeneration commands in
STATUS.md d9-p12):

Structure (asn1parse-confirmed on all refs):
- PFX v3 = SEQUENCE { INTEGER 3, authSafe ContentInfo, macData }.
  authSafe contentType = pkcs7-data 1.2.840.113549.1.7.1 (NOT .7.2);
  content = [0] EXPLICIT -> OCTET STRING whose octets are the BER of
  AuthenticatedSafe - those octets are what the MAC covers.
- AuthenticatedSafe = SEQUENCE OF ContentInfo. openssl 3.x default:
  CI0 = encryptedData (1.2.840.113549.1.7.6), [0] = PKCS#7
  EncryptedData SEQUENCE { INTEGER version 0, algId, encryptedContent }
  wrapping SafeList { certBag }; CI1 = data (1.7.1), [0] -> OCTET
  STRING wrapping SafeList { pkcs8ShroudedKeyBag } (the key bag is
  already shrouded, so its outer ContentInfo is plaintext). Mirror
  this split.
- SafeBag = SEQUENCE { bagId OID, bagValue [0] EXPLICIT, bagAttributes
  SET }. Reference children tags: 06, A0, **31 - bare SET, not [1]
  IMPLICIT (A1)**. bagAttributes = SET OF Attribute; each Attribute =
  SEQUENCE { OID, SET OF values }.
- certBag: bagValue[0] = CertBag { certId x509Certificate
  1.2.840.113549.1.9.22.1, cert [0] -> OCTET STRING(cert DER) }.
- pkcs8ShroudedKeyBag: bagValue[0] = EncryptedPrivateKeyInfo (PKCS#8)
  SEQUENCE { AlgorithmIdentifier, OCTET STRING } - **NO version
  INTEGER** (the version belongs to CI0's EncryptedData, not here).
- macData = SEQUENCE { DigestInfo SEQUENCE { AlgId { digest OID, NULL },
  OCTET STRING digest }, salt OCTET STRING (8 bytes), INTEGER iters }.
- Default attributes: localKeyID (1.2.840.113549.1.9.21) on BOTH bags,
  same value = **SHA-1 of the whole certificate DER** (verified on
  h.p12 + ref2.p12 - NOT sha1(SPKI), NOT sha1(publicKey)).
  friendlyName (1.9.20, BMPString) is OPTIONAL - plain export omits
  it (ref2.p12's "test" came from its generation command, not a
  default).

Crypto:

- MAC (RFC 7292 5.1-5.2 + B.2): key = KDF(ID=3, BMP password + 0x0000
  terminator, salt, iterationCount, length = digest output size); the
  MAC covers the **contents of the Data inside the authSafe
  ContentInfo** - the BER of AuthenticatedSafe exactly as placed in the
  OCTET STRING (not the outer PFX DER). Both refs verified.
- The B.2 KDF diversifier D is **64 bytes** (v/8 copies of the ID byte
  with v = 512 bits). An 8-byte D silently derives the wrong key - that
  was the entire MAC-mismatch mystery.
- Digest OIDs openssl writes: SHA-1 = 1.3.14.3.2.26 (OIW, per RFC 7292),
  SHA-256 = 2.16.840.1.101.3.4.2.1.
- PBES2 safe contents (openssl's choice; we mirror it):
  PBKDF2-HMAC-SHA256 (explicit prf), 2048 iterations, 16-byte salt,
  AES-256-CBC - with the password as **raw bytes, no BMP** (PKCS#5 has
  no BMP rule; BMP guards only the MAC and legacy PBE). Verified: raw
  password decrypts to valid DER, BMP does not.
- Writer consequence: the password is encoded DIFFERENTLY per use -
  BMP+NULL for the MAC (and legacy PBE), raw for the PBES2 KDF.
  OPEN: browser (NSS) interop for PBES2 password encoding is
  unverified - test the import in d9-deploy; if the browser chokes,
  fall back to legacy 3DES PBE (BMP everywhere, widest import support).
- Acceptance: `openssl pkcs12 -info -passin pass:...` reads our file +
  a real browser import succeeds.

**IMPLEMENTED 2026-12-30: internal/p12** - stdlib-only writer emitting
exactly the layout above (PFX v3; CI0 encryptedData{certBag}, CI1
data{pkcs8ShroudedKeyBag}; PBES2/PBKDF2-HMAC-SHA256 + AES-256-CBC;
SHA-256 MAC via the B.2 KDF with a 64-byte diversifier; localKeyID =
SHA-1(certDER) on both bags; optional friendlyName + CA chain).
Verified against openssl 3.5.7: `-info` reads it, key + cert
round-trip identical, a flipped byte yields "Mac verify error", and a
CA chain rides as a second cert bag. Tests: internal/p12 (hermetic
structure + openssl acceptance/tamper/round-trip). Remaining manual
step: browser (NSS) import in d9-deploy (the OPEN above).

Follow-ups (explicitly not day-one): cert rotation + revocation, master-key
rotation with re-encryption, zero-knowledge per-nut keys.

## Phase 1 breakdown (user's 10k layout, 2026-12-27)

Scope of "Ubuntu server and storage foundation", item by item:

1. **Install Ubuntu Server LTS** - target = any stock Ubuntu 22.04/24.04
   server install (hosting decision). `install.sh` is the entry point;
   bare-metal install is the user's, we assume a fresh LTS box.
2. **Networking, hostname, static IP, discovery** - install.sh sets
   hostname `peanut-server` (or from config), documents static-IP setup
   (netplan snippet); **mDNS discovery** built in: peanutd advertises
   `_peanut._tcp` (host: 9465) so connectors/dashboard find it on the LAN
   without knowing the IP.
3. **Storage pools (ZFS or LVM)** - D2 above: ZFS default, LVM fallback;
   engine is POSIX+SQLite only.
4. **Quotas + capacity monitoring** - ZFS `quota`/`refquota` on the pool
   (or disk-usage guard for LVM); peanutd exposes `/api/health` (store
   bytes used/free, growth, oldest object) + a config-level high-water
   mark that raises an alert state (consumed by the Phase 6 dashboard;
   Phase 1 = the endpoint + log).
5. **User accounts, permissions, auth** - dedicated `peanut` system user
   owns the store (no setuid, no root at runtime); per-machine tokens for
   the API; admin session for the dashboard (Phase 6) reuses token auth.
6. **Encrypted client/server comms** - TLS in v1 (D4): self-signed CA
   generated at install, pinned by connectors via enroll token.
7. **Automatic server health monitoring** - systemd unit with
   `Restart=always` + a `peanut-health.service` timer (5 min) that runs
   `peanutd --check` (store writable, sha256 selftest, capacity, sqlite
   integrity PRAGMA) and logs/raises state; journal is the v1 alert sink.
8. **Config backup and recovery** - `peanut config export` -> single
   tarball (config + meta.sqlite snapshot + CA cert + token list);
   `peanut config import` restores it. The big store is the Phase 5
   recovery domain; config is small and restored in one step.

## Open questions

- (none blocking Phase 1)
