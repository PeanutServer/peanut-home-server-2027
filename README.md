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
  `enroll` with no arguments scans the LAN for a running Shell, downloads
  and pins its CA, and asks for a name - the whole client-side setup.
- `install.sh` - idempotent installer for any stock Ubuntu 22.04+ server.
  It walks through a short questionnaire: what to call this Shell (the
  server that holds all backups and where administration happens), the
  admin login/password, and where the storage pool should live (local
  folder, mounted disk, SMB share, USB drive - any POSIX path). The
  daemon then exposes the storage pool to a browser-based admin UI
  (Phase 6) via `/api/pool/browse`.

## Install

```bash
sudo ./install.sh
```

The installer creates the `peanut` system user, installs the binaries to
`/opt/peanut`, asks the administrator a few questions (Shell name, admin
login/password, storage pool location), writes `/etc/peanut/peanut.toml`
(first run only), installs the systemd unit plus a 5-minute health-check
timer, and runs a selftest before finishing.

## Quick start

```bash
# on the server
sudo systemctl status peanutd

# from any machine on the LAN - the Shell is found automatically:
./peanut enroll
```

`peanut enroll` scans your local network, lists the Shells it finds, and
asks: *Name this nut, which will be backed up into the Shell.* It downloads
the Shell's self-signed CA and pins it in `~/.config/peanut/` together with
the machine name and enrollment token, so `status` and friends work with no
flags afterwards.

Explicit addressing still works if you prefer it:

```bash
./peanut status --server https://192.168.1.50:9465 --ca ca.crt
./peanut enroll office-pc --server https://192.168.1.50:9465 --ca ca.crt
```

## The mascot

The Shell wears its face in the UIs: the 256×256 mascot thumbnail is embedded
in the daemon and served at `GET /api/mascot` (public, image/png) for the
web admin UI, and installed to `/opt/peanut/assets/mascot.png` for the
desktop client. One asset, no extra downloads.

## Trust

The CA certificate lives at `/var/lib/peanut/certs/ca.crt` on the Shell
(self-signed, generated at install time - no public CA needed). Pass `--ca`
to pin it, or `--insecure` for quick local testing.

## Repository layout

```
cmd/peanutd/      server daemon
cmd/peanut/       client CLI
internal/config/  configuration (TOML)
internal/auth/    admin login (PBKDF2-SHA256)
internal/store/   content-addressed object store + SQLite index
internal/api/     HTTPS API (status / health / machines / enroll / login / pool)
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
