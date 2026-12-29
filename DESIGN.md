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
1. detect candidate data disks (non-root, non-boot; asks if ambiguous),
2. install binary + systemd unit + create dirs (chown peanut),
3. init meta.sqlite, run `peanutd --check` (mounts, disk free, sha256 selftest),
4. report: `peanutd` active, store at <disk>, endpoint http://<host>:9465/.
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
- Phase 2 connector speaks the same API over HTTPS/JSON; auth = per-machine
  token (generated at enroll). **TLS in v1** (user Phase-1 item 6):
  self-signed server cert, connectors pin the CA via the enroll token
  (no public CA, no internet needed - fits recovery independence).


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
