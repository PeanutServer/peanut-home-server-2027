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

## Files

- STATUS.md - this file
- DESIGN.md - design doc: decisions D1-D4 (stack, storage layout, install, ports)
- cmd/peanutd, cmd/peanut, internal/{config,store,api,fsinfo} - code
- install.sh, peanutd.service, peanut-health.{service,timer} - deployment

## Run / deploy steps

- Dev: go build ./... && ./bin/peanutd --dev (uses ./data, ./peanut.toml)
- Test: go test ./...
- Deploy: sudo ./install.sh on a stock Ubuntu 22.04+ server
- Client: ./bin/peanut status --server https://<ip>:9465 --ca <ca.crt>

## If it doesn't work - triage

- Daemon: journalctl -u peanutd -e ; selftest = peanut health --ca ...
- Store: integrity check in /api/health; store is at /var/lib/peanut
- TLS: certs at /var/lib/peanut/certs/ (regen: delete dir, restart)
