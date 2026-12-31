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
- `peanut` - the client CLI: `status`, `health`, `machines`, `enroll`,
  `backup`, `restore`, `schedule`, `watch`. `enroll` with no arguments
  scans the LAN for a running Shell, downloads and pins its CA, and asks
  for a name - the whole client-side setup.
- `poolctl` - privileged helper: the daemon invokes it via a sudoers
  entry (NOPASSWD) for the root-only pool operations (mount a disk or
  an SMB share). The daemon itself never runs as root.
- `install.sh` - idempotent installer for any stock Ubuntu 22.04+ server.
  It walks through a short questionnaire: what to call this Shell (the
  server that holds all backups and where administration happens) and the
  admin login/password. Where the storage pool lives is chosen afterwards,
  in the one-time web wizard (any POSIX path: local folder, mounted disk,
  SMB share, USB drive). When it finishes it prints the exact URL to open
  (https://<server-ip>:9465); plain http://<server> also works - it
  redirects to the dashboard. The daemon then exposes the storage pool to
  a browser-based admin UI (Phase 6) via `/api/pool/browse`.

## Install

```bash
sudo ./install.sh
```

The installer creates the `peanut` system user, installs the binaries to
`/opt/peanut`, asks the administrator two questions (Shell name, admin
login/password), writes `/etc/peanut/peanut.toml` (first run only),
installs the systemd unit plus a 5-minute health-check timer, and runs a
selftest before printing the address to open - https://<server-ip>:9465 -
where a one-time web wizard finishes the setup, including choosing the
storage pool.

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

## Security (D9 - in progress)

- **At rest** (built, in tree): every object is stored as AES-256-GCM
  ciphertext under a 0600 master key that lives in the data dir, not on
  the pool - a stolen pool drive yields ciphertext only. The object id
  stays SHA-256(plaintext), so global dedup is untouched, and objects
  written before encryption were enabled read back unchanged.
- **In identity** (next layer, DESIGN.md D9): each nut gets a
  Shell-signed client certificate at enroll (its private key never
  leaves the machine), the server resolves the machine from that cert
  (mTLS), and `/api/login` is cert-gated with per-IP rate-limit and
  lockout. STATUS.md carries the live task board.

## Repository layout

```
cmd/peanutd/       server daemon
cmd/peanut/        client CLI (enroll / backup / restore / schedule / watch)
cmd/poolctl/       privileged helper (pool mount ops via sudoers)
internal/config/   configuration (TOML)
internal/auth/     admin login (PBKDF2-SHA256)
internal/store/    content-addressed object store + SQLite index
internal/api/      HTTPS API (status / health / machines / enroll / login / pool)
internal/crypto/   at-rest encryption (AES-256-GCM object frames)
internal/beacon/   LAN presence beacon + idempotent backup nudges
internal/schedule/ Shell-side overdue-backup monitor (nudges lapsed nuts)
internal/fsinfo/   storage-mount detection (SQLite journal-mode choice)
internal/helper/   runs cmd/poolctl (the privileged helper)
```

## License

Proprietary. See [LICENSE](LICENSE); third-party component licenses are in
[THIRD-PARTY-LICENSES.txt](THIRD-PARTY-LICENSES.txt).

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
