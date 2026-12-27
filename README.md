# Peanut Home Server

One server protects every computer in the household: automatic backups,
global deduplication, centralized management, and complete bare-metal
recovery over the LAN. A modern recreation of Windows Home Server 2011.

## Principles

1. **Global deduplication** - one copy of identical data across the whole
   household, not one copy per machine.
2. **Storage independence** - the store can live on any POSIX path: a
   local disk or folder, a shared SMB drive, a USB stick (ext/NTFS/FAT32),
   or a shared VM folder. The engine detects the filesystem, adapts its
   SQLite journal mode to match, and reports it in the health endpoint.
   ZFS, LVM and the rest are just one more allowed substrate.
3. **Recovery independence** - a machine can be restored with no internet,
   no cloud, and no working copy of its original OS.

## Components

- `peanutd` - the server daemon (Go, single static binary): content-addressed
  object store, SQLite index, HTTPS API on port 9465.
- `peanut` - the client CLI: `status`, `health`, `machines`, `enroll`.
- `install.sh` - idempotent installer for any stock Ubuntu 22.04+ server.

## Install

```bash
sudo ./install.sh
```

The installer creates the `peanut` system user, installs the binaries to
`/opt/peanut`, writes `/etc/peanut/peanut.toml` (first run only), sets up a
ZFS dataset when ZFS is available (plain directory otherwise), installs the
systemd unit plus a 5-minute health-check timer, and runs a selftest before
finishing.

## Quick start

```bash
# on the server
sudo systemctl status peanutd

# from any machine on the LAN
./peanut status   --server https://192.168.1.50:9465 --ca ca.crt
./peanut enroll   office-pc --server https://192.168.1.50:9465 --ca ca.crt
```

The CA certificate lives at `/var/lib/peanut/certs/ca.crt` (self-signed and
generated at install time - no public CA needed). Pass `--ca` to pin it, or
`--insecure` for quick local testing.

## Repository layout

```
cmd/peanutd/      server daemon
cmd/peanut/       client CLI
internal/config/  configuration (TOML)
internal/store/   content-addressed object store + SQLite index
internal/api/     HTTPS API (status / health / machines / enroll)
```

## Development

```bash
go build -o bin/peanutd ./cmd/peanutd
go build -o bin/peanut  ./cmd/peanut
go test ./...
./bin/peanutd --dev        # dev mode: ./data + ./peanut.toml
```

## Roadmap

1. Ubuntu server and storage foundation *(this release: store, API, install, health)*
2. Windows Connector and first successful backup
3. Incremental backup and global deduplication
4. Linux Connector
5. Recovery USB and full LAN restoration
6. Management dashboard
7. File-level recovery and retention
8. AI administration
9. Reliability, testing and deployment polish
