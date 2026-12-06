# muxsocks

Multiplexed SOCKS5 proxy over a single OpenSSH `stdio` session using `yamux` — works even when `AllowTcpForwarding no` is enforced on the SSH server.

## Build

```powershell
# Current platform
$env:CGO_ENABLED="0"; go build -ldflags="-s -w" -o muxsocks.exe .

# Windows + Linux static binaries into dist/
.\scripts\build.ps1
```

## Usage

Deploy the static `muxsocks` binary to the remote SSH host (e.g. `/usr/local/bin/muxsocks` or `./muxsocks`), then start the local SOCKS5 proxy:

```powershell
muxsocks client -listen 127.0.0.1:1080 -- user@host ./muxsocks server
```

`muxsocks client` automatically prepends `-T -e none -o ClearAllForwardings=yes` before your SSH arguments to keep `stdio` binary-clean.

Test with `curl`:

```powershell
curl.exe --socks5-hostname 127.0.0.1:1080 https://ifconfig.me
```

## Testing

```powershell
# Go unit & integration tests (in-memory + OS pipe subprocesses)
go test -v ./...

# End-to-end Vagrant VirtualBox verification (AllowTcpForwarding no)
.\scripts\verify_vagrant.ps1
```
