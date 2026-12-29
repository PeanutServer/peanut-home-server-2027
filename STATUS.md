# Peanut Home Server 2027 - STATUS

Source of truth for the project. Read FIRST after any crash/compaction.

## What

Recreate and modernize Windows Home Server 2011. One central server protects
every computer in the household, automatically, with efficient storage,
centralized management, and complete bare-metal recovery over the LAN.

## Development order

| Phase | Deliverable |
|---|---|
| 1 | Ubuntu server and storage foundation |
| 2 | Windows Connector and first successful backup |
| 3 | Incremental backup and global deduplication |
| 4 | Linux Connector |
| 5 | Recovery USB and full LAN restoration |
| 6 | Management dashboard |
| 7 | File-level recovery and retention |
| 8 | AI administration |
| 9 | Reliability, testing and deployment polish |

## Architectural principles (LOCKED IN - 2026-12-27)

1. **Global deduplication** - One copy of identical data across the entire
   household, not one copy per computer.
2. **Storage independence** - The backup engine should not depend on ZFS or
   LVM. Those are storage backends, not backup formats.
3. **Recovery independence** - The server must be able to restore a computer
   without internet access, cloud services, or a functioning installation of
   the original operating system.

## Current state

- 2026-12-27: project started. Phase 1 not begun. No code yet.
- 2026-12-27: renamed Windows Home Server 2027 -> Peanut Home Server 2027 (user).
- 2026-12-27: hosting decision (user): the server must install on ANY stock Ubuntu
  server installation - no dedicated/pre-built hardware, no custom image.
  Phase 1 = a portable install onto a plain Ubuntu server (package + service
  layout, disk layout chosen at install time from whatever disks are present).
- 2026-12-28: UX direction set (user): VERY user friendly is the main goal.
  Web-first flow: thin installer -> browser wizard -> dashboard.
  - Thin installer: ./install.sh does all plumbing, NO questionnaire -
    auto-escalate to root (privilege check exists at install.sh:21; turn the
    bare fail into exec sudo), create the peanut user, install binaries,
    hardened unit (daemon runs as unprivileged `peanut` - keep it that way;
    a LAN-facing HTTPS daemon must not be root), safe default pool
    (/var/lib/peanut), selftest, then print: "Run ./install.sh and then
    visit https://<ip>:9465 to set up." The CLI questionnaire survives only
    as the --yes/CI + power-user path.
  - Privilege model: root at install time only + a small privileged helper
    the daemon invokes for ops the wizard needs (mount a disk/SMB, map
    drives, change pool/config) - a sudoers drop-in letting `peanut` run
    one helper (e.g. /usr/lib/peanut/poolctl) NOPASSWD. No setuid; the
    daemon never root.
  - One-time web wizard, reachable BEFORE the login wall (it creates the
    login): name the Shell -> create admin -> choose storage pool (reuse
    /api/pool/browse) -> verify (write test, capacity) -> "your Shell is
    ready." The daemon needs an explicit setup state (unconfigured ->
    configured) in /api/status so the SPA can route wizard vs dashboard.
  - Dashboard (ongoing): health + capacity, Nuts with backup state,
    "add a computer" (QR code + copy-paste enroll command), settings
    (rename, change pool, reset).
  - Frontend: static SPA embedded in the daemon via go:embed (same pattern
    as the mascot) - single binary, no runtime deps.
  - First visit over self-signed TLS: friendly one-time "trust this page"
    step inside the wizard (Pi-hole pattern); CA downloadable at /api/ca.
  - Sequencing: setup state + setup endpoints + wizard skeleton first; does
    not block the Phase 2 backup engine. Phase 6 (dashboard) is effectively
    the main UX vehicle from here on.
  - Beacons (user 2026-12-28, both wanted):
    1. LAN presence beacon ON THE SHELL - the Shell broadcasts its presence
       so client installs auto-find it (complements the existing subnet scan
       in `peanut enroll`; mDNS vs small UDP beacon = TBD).
    2. Client status indicator on every Nut - the peanut mascot as a tray
       icon (Windows tray / Linux appindicator), installed with the
       connector; mirrors /api/health + that machine's backup state
       (last/next backup, error). Healthy = the peanut; not OK = turns red
       or becomes a ROTTED BLACK PEANUT (user's idea - fun, exact states
       TBD when the connector UI is built).
- (update this section in the SAME session as the work - it is the compaction handoff)

## Phase 1 progress

- 2026-12-27: Phase 1 core SHIPPED (local + pushed).
  - peanutd (Go daemon): content-addressed object store (SHA-256, 2-level
    fanout), SQLite index (WAL), HTTPS API :9465 (status/health/machines/
    enroll), self-signed CA + server cert, TLS 1.2 min, capacity high-water
    alert + index integrity check in /api/health.
  - peanut (CLI): status/health/machines/enroll, --ca pinning, --insecure.
  - install.sh: idempotent, stock Ubuntu 22.04+; user, /opt/peanut binaries,
    /etc/peanut config, ZFS-aware pool, systemd unit + 5min health timer,
    selftest.
  - Tests: 8 store + 2 config, all green. E2E verified: enroll 2 machines,
    status/health/machines over pinned TLS, no-CA correctly rejected.
  - Repo: https://github.com/PeanutServer/peanut-home-server-2027 (private),
    main @ 857b368. Commit identity: PeanutServer (noreply email) -
    NO agent/hermes/ai fingerprints in tree (only "AI administration" =
    user's own Phase 8 name in roadmap).
- 2026-12-27: Three architectural principles LOCKED (DESIGN.md D6):
  global dedup, storage independence (ANY POSIX path: local disk, SMB
  share, USB ext/NTFS/FAT32, VM shared folder - user-clarified scope),
  recovery independence. Storage independence now machine-enforced:
  internal/fsinfo detects the mount (/proc/mounts + statfs fallback),
  store auto-picks SQLite journal mode (WAL local / DELETE on
  network+FUSE), /api/health reports store_fs + mountpoint + journal
  mode + warnings, conformance test bans backend names outside
  internal/fsinfo. Verified live: ext4 -> WAL, health JSON correct.
  15 tests green.
- 2026-12-27: GitHub auth = classic PAT for user PeanutServer (gh CLI,
  token in ~/.config/gh/hosts.yml on this box). gh auth setup-git done.
- 2026-12-27: Install questionnaire + Shell/Nut naming + admin auth +
  storage-pool browser API (local + live-verified on this box).
  - install.sh now asks: (1) "What would you like to call this Shell, where
    all of your backups are held, and administration takes place?"
    (default: hostname), (2) admin login (default admin), (3) admin
    password x2 (min 8, PBKDF2-verified match), (4) storage pool location -
    menu of auto-detected mount points + "type a path" (SMB/USB/VM folder
    allowed, any POSIX path - storage independence), with a sanity check
    that the path exists, is a dir, is writable, and has >= 1 GiB.
    --yes/CI path uses the largest local mount; existing config is kept
    (re-run safe). Selftest now retries up to 15 s (first-run CA generation)
    and matches pretty-printed JSON.
  - internal/auth: PBKDF2-SHA256 (crypto/pbkdf2 stdlib, 310k iters, salted,
    constant-time compare), format pbkdf2-sha256$iter$salt$hash;
    "not configured" when unset (auth-off for dev).
  - API: POST /api/login (admin session token), GET /api/ca (public CA pin),
    GET /api/pool/browse?path= (storage-pool browser for the Phase 6 admin
    UI: entries with size/free/total, parent path, .. when not at root),
    GET /api/status now reports shell name.
  - cmd/peanut: interactive `peanut enroll` with no args - scans the first
    non-loopback interface's subnet (or its /24 slice on bigger networks)
    for Shells, prints "Pick a shell from this list we found running on
    your local network", downloads + pins the CA to ~/.config/peanut/,
    asks "Name this nut, which will be backed up into the Shell", saves
    server/name/token config for flagless use.
  - Certs: server cert now SANs hostname + localhost + 127.0.0.1 + all LAN
    IPv4s (discovery-by-IP works); CA/server certs 0644 (public pinning
    docs), keys 0600.
  - Live E2E on this box: install questionnaire -> TestShell + admin;
    enroll by discovery (found 172.20.0.3, pinned CA, named kitchen-pc);
    direct enroll office-pc; login 200/401; pool browse /var + /var/lib/peanut.
  - Tests: 24 green (was 15).
- 2026-12-27: Mascot in the package (user provided, hosted at
  funnymaxxx.com/post/cc29ea8b71d30251; original 768x768 PNG, 362 KB).
  internal/api/mascot.png = 256x256 thumbnail (54.8 KB) embedded in the
  daemon via go:embed (blank import _ "embed" — the directive does not
  count as a package use), served at GET /api/mascot (public image/png,
  1d cache — branding, needed by the login screen before auth). install.sh
  also ships it to /opt/peanut/assets/mascot.png for the desktop client.
  TestMascot (status 200, content-type, PNG signature). 25 tests green.

- 2026-12-29: Storage pool is settable at setup (web wizard), per the
  user's plan: BLANK pool at install, daemon runs "unconfigured", the
  pre-login wizard completes setup (shell name + admin login + pool)
  and persists to peanut.toml. Pool picker: local-path input with a
  directory browser (GET /api/browse) + "map a network drive" panel
  (host/share/user/password) that runs through the new privileged
  helper cmd/poolctl (sudo -n; NOPASSWD sudoers entry
  /etc/sudoers.d/peanut; cifs-utils needed on the host, install.sh
  hints at it). config: pool + helper_path keys; normalize migrates a
  pre-existing <data_dir>/store to pool=<data_dir> (old single-dir
  layout — verified live: dev box adopted /var/lib/peanut, fixtures
  intact). SetupComplete = admin hash + pool. New endpoints:
  /api/setup GET+POST, /api/browse, pool change in /api/settings
  POST; /api/status gained setup/pool fields, /api/health gained
  store_mountpoint. install.sh: builds poolctl to /opt/peanut,
  no longer pre-creates store/ (its existence = migration trigger).
  Wizard prefill gotcha: a prefilled input + user typing = append,
  so #w-shell prefills only when admin_set (re-run), blank on a
  fresh install. TestMascotAndWebUI + TestSetupFlow cover the wizard
  round-trip. 31 tests green (counted with subtests). Deployed to dev box (peanutd + poolctl
  in /opt/peanut, sudoers entry, restarted as user peanut).

- 2026-12-29: Backup/restore path + D7 client-primary schedule with a
  Shell fallback nudge (user). DESIGN.md D7 documents the model.
  - Object endpoints (the actual backup/restore path; D6.1 dedup):
    PUT/GET /api/objects/{sha} (content-addressed, one copy per unique
    blob); POST /api/files + GET /api/files register/list a machine's
    file manifest (name + sha + size); POST /api/machines/backup stamps
    a machine's last-backup time.
  - Client: `peanut backup <dir>` walks a directory, PUTs each changed
    file's bytes by sha256 (skips already-present objects), registers the
    manifest, stamps last-backup. `peanut restore <machine> [--target]`
    lists the machine's files and GETs each object back.
  - Scheduling is CLIENT-PRIMARY (D7): the nut's own OS scheduler
    (systemd timer / Task Scheduler) runs `peanut backup` on schedule.
    `peanut schedule <when>` (e.g. 10:00) tells the Shell the window
    (POST /api/machines/schedule) so the Shell keeps the fallback record.
  - Shell FALLBACK nudge: new internal/schedule package runs a 30s
    monitor (peanutd) that finds scheduled nuts whose window has lapsed
    by > OverdueGrace (5 min, clock-skew/slow-backup headroom) and
    broadcasts a beacon nudge: a frame with kind "backup", the nut name,
    and a nonce. The nut's `peanut watch <dir>` (persistent listener)
    catches its own nudge and runs a backup; the nonce makes it
    idempotent (a retransmit or a second missed tick is not a second
    backup). The nudge is a one-way UDP poke - no open TCP connection
    needed, so a nut behind NAT still gets it.
  - Beacon: Ad gains optional kind/nut/nonce (omitempty - old clients
    read shell/port harmlessly); BackupFrame() builds a nudge; Discover()
    skips kind "backup" frames so a nudge never masquerades as a presence
    ad.
  - Web UI: the storage-pool picker + folder rows show a peanut folder
    icon (cosmetic). Pool stays BLANK by default (no implicit default).
  - Tests: 43 green (was 31) - object/file/backup/schedule endpoints,
    schedule monitor (overdue-nudge, dedup-same-window, re-nudge-next-
    window, no-schedule, never-backed-up), BackupFrame fields,
    Discover-skips-nudge. Not yet deployed.

## Files

- STATUS.md - this file
- DESIGN.md - design doc: decisions D1-D4 (stack, storage layout, install, ports)
- cmd/peanutd, cmd/peanut, internal/{config,store,api,auth,fsinfo} - code
- install.sh, peanutd.service, peanut-health.{service,timer} - deployment

## Run / deploy steps

- Dev: go build ./... && ./bin/peanutd --dev (uses ./data, ./peanut.toml)
- Test: go test ./...
- Deploy: sudo ./install.sh on a stock Ubuntu 22.04+ server
- Client: ./bin/peanut enroll (interactive, LAN discovery)
- Client: ./bin/peanut status --server https://<ip>:9465 --ca <ca.crt>

## If it doesn't work - triage

- Daemon: journalctl -u peanutd -e ; selftest = peanut health --ca ...
- Store: integrity check in /api/health; store is at /var/lib/peanut
- TLS: certs at /var/lib/peanut/certs/ (regen: delete dir, restart)
