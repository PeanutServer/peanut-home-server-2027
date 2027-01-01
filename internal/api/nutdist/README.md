# internal/api/nutdist

Client packages served by the /nut/ portal. `./build-dist.sh` generates
these before peanutd is built, so they ride embedded inside the daemon
and every Shell can hand its own clients to the LAN:

- `peanut.exe` - the Windows client (one 32-bit build, XP through 11)
- `peanut-amd64.deb` / `peanut-arm64.deb` - the Debian-family package
- `peanut.rpm` - the Red Hat-family package

The artifacts themselves are gitignored; only this README is committed
so a fresh clone still builds (downloads answer 503 until build-dist.sh
has run).
