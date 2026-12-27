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

## Files

- STATUS.md - this file
- DESIGN.md - design doc: decisions D1-D4 (stack, storage layout, install, ports)

## Run / deploy steps

- TBD - Phase 1 decides the server host, disk layout, and service layout.

## If it doesn't work - triage

- TBD
