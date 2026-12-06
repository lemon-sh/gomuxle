# Architecture Specification: Multiplexed SOCKS5 over SSH `stdio` (`muxsocks`)

## 1. Objective & Constraints

Implement a single static binary (`muxsocks`) that exposes a local SOCKS5 proxy on `127.0.0.1:1080` and tunnels all traffic through a single OpenSSH `session` channel (`stdin`/`stdout`).

* **Bypass disabled port forwarding:** Operates when `AllowTcpForwarding no` is enforced on the SSH server (no `direct-tcpip` channels).
* **Single outer connection:** Multiplexes all concurrent proxy streams inside one SSH process.
* **No TCP-over-TCP:** Terminates TCP locally and re-originates TCP remotely; `yamux` frames raw stream bytes rather than inner IP/TCP packets, preventing nested retransmission timers.
* **Remote DNS resolution:** Supports `SOCKS5h` (`ATYP 0x03` domain resolution) on the remote host without DNS leaks.
* **Zero runtime dependencies:** Compiles as a self-contained static binary (`CGO_ENABLED=0`) for both client and server hosts.

---

## 2. End-to-End Data Flow

1. **SSH Tunnel Boot:** `muxsocks client` spawns `ssh` as a child subprocess with PTY disabled and captures its `stdin` and `stdout` pipes.
2. **Session Multiplexing:** `muxsocks client` initializes a `yamux.Client` session over `(stdout, stdin)`. On the remote host, `muxsocks server` initializes a `yamux.Server` session over `(os.Stdin, os.Stdout)`.
3. **Local Accept & Stream Open:** A local application connects via TCP to `127.0.0.1:1080`. The client accepts the socket, opens a new `yamux` stream (`session.Open()`), and copies bytes bidirectionally without parsing SOCKS5 locally.
4. **Remote SOCKS5 Termination:** `muxsocks server` accepts each `yamux` stream (`session.Accept()`) and passes it directly to a SOCKS5 protocol handler (`[github.com/armon/go-socks5](https://github.com/armon/go-socks5)` or equivalent).
5. **Egress:** The remote SOCKS5 handler negotiates the SOCKS5 handshake, resolves target hostnames on the remote machine, dials outbound TCP connections, and relays payload bytes back through the `yamux` stream.

---

## 3. Component Design

### A. `stdioRWC` Transport Adapter

* Wraps an `io.Reader` (`stdout` on client, `os.Stdin` on server) and an `io.WriteCloser` (`stdin` on client, `os.Stdout` on server) to satisfy `io.ReadWriteCloser` for `yamux`.
* `Close()` closes the underlying `WriteCloser`.

### B. Client Mode (`muxsocks client [flags] -- <ssh-args...>`)

* **Subprocess Management:** Launches `exec.Command("ssh", sshArgs...)` with `cmd.Stderr = os.Stderr`. Monitors `cmd.Wait()` so the client exits cleanly if the SSH connection drops.
* **Multiplexer:** Instantiates `yamux.Client` using `stdioRWC`.
* **Listener:** Binds `net.Listen("tcp", listenAddr)` (default `127.0.0.1:1080`).
* **Relay Worker:** For each accepted `localConn`:
* Opens a `yamux` stream via `session.Open()`.
* Spawns two `io.Copy` goroutines (`localConn -> stream` and `stream -> localConn`).
* Closes both `localConn` and `stream` as soon as either copy direction finishes or errors, preventing leaked descriptors.



### C. Server Mode (`muxsocks server`)

* **SOCKS5 Engine:** Initializes a SOCKS5 server instance (`socks5.New(&socks5.Config{})`) using default remote DNS resolution and outbound TCP dialing.
* **Multiplexer:** Instantiates `yamux.Server` over `os.Stdin` and `os.Stdout`.
* **Accept Loop:** Calls `session.Accept()` in a loop; for each stream, spawns a goroutine that calls `srv.ServeConn(stream)` and closes `stream` on return.

---

## 4. Transport & Protocol Invariants

* **Binary-Clean `stdio`:** SSH must be invoked with `-T` (disables PTY allocation so `0x0a` is not translated to `0x0d 0x0a`) and `-e none` (disables `~.` escape sequence interception).
* **Strict `stdout` Isolation:** Neither `muxsocks server` nor the remote user's shell startup scripts may write text or logs to `stdout`. All diagnostic output must go exclusively to `stderr`.
* **Config Isolation:** Pass `-o ClearAllForwardings=yes` to `ssh` so `~/.ssh/config` directives do not attempt forbidden port forwards.
* **Keepalive:** Rely on `yamux` default keepalives (or `ServerAliveInterval` in SSH) to detect half-open network drops promptly.

---

## 5. CLI & Build Specification

* **Invocation:**
* Server: `muxsocks server`
* Client: `muxsocks client -listen 127.0.0.1:1080 -- -T -e none -o ClearAllForwardings=yes user@host ./muxsocks server`


* **Dependencies:**
* `[github.com/hashicorp/yamux](https://github.com/hashicorp/yamux)`
* `[github.com/armon/go-socks5](https://github.com/armon/go-socks5)` (or maintained fork)


* **Build:**
* `CGO_ENABLED=0 go build -ldflags="-s -w" -o muxsocks .`



---

## 6. Acceptance Criteria

1. **Single SSH Socket:** Running multiple parallel transfers through `127.0.0.1:1080` produces exactly one established SSH TCP connection on the host.
2. **Remote DNS & Egress:** `curl --socks5-hostname 127.0.0.1:1080 [https://ifconfig.me](https://ifconfig.me)` succeeds and returns the remote SSH server's IP address.
3. **Port-Forwarding Disabled Compatibility:** Tunnel establishes and passes traffic when the remote `sshd_config` sets `AllowTcpForwarding no`.
4. **Clean Teardown:** Terminating the SSH process causes `muxsocks client` to exit non-zero without hanging goroutines; closing a proxied client closes its corresponding `yamux` stream and remote socket.