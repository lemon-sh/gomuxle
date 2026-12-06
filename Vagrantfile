# -*- mode: ruby -*-
# vi: set ft=ruby :

Vagrant.configure("2") do |config|
  config.vm.box = "bento/ubuntu-22.04"
  config.vm.box_architecture = "amd64"
  config.vm.hostname = "muxsocks-test"

  config.vm.provider "virtualbox" do |vb|
    vb.memory = "1024"
    vb.cpus = 1
  end

  # Provision Linux static binary and configure sshd with AllowTcpForwarding no.
  config.vm.provision "file", source: "dist/muxsocks-linux-amd64", destination: "/tmp/muxsocks"

  config.vm.provision "shell", inline: <<-'SHELL'
    set -euo pipefail

    install -m 0755 /tmp/muxsocks /usr/local/bin/muxsocks
    rm -f /tmp/muxsocks

    # Enforce AllowTcpForwarding no to verify muxsocks bypasses SSH port forwarding.
    mkdir -p /etc/ssh/sshd_config.d
    cat <<'EOF' > /etc/ssh/sshd_config.d/99-muxsocks-test.conf
AllowTcpForwarding no
PermitTunnel no
EOF

    # Ensure main sshd_config does not override with an earlier AllowTcpForwarding yes.
    sed -i 's/^[[:space:]]*AllowTcpForwarding.*/# &/' /etc/ssh/sshd_config
    sshd -t
    systemctl restart ssh || systemctl restart sshd

    # Add a VM-only hostname for remote DNS resolution verification (no local DNS leak).
    if ! grep -q "muxsocks-remote-only.test" /etc/hosts; then
      echo "127.0.0.1 muxsocks-remote-only.test" >> /etc/hosts
    fi

    # Start a tiny localhost-only HTTP test endpoint inside the VM on port 18080.
    cat <<'EOF' > /usr/local/bin/muxsocks-test-http.py
import http.server
import socketserver

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"muxsocks-vm-ok\n")

    def log_message(self, format, *args):
        pass

class Server(socketserver.ThreadingTCPServer):
    allow_reuse_address = True

Server(("127.0.0.1", 18080), Handler).serve_forever()
EOF

    cat <<'EOF' > /etc/systemd/system/muxsocks-test-http.service
[Unit]
Description=muxsocks local test HTTP server
After=network.target

[Service]
Type=simple
ExecStart=/usr/bin/python3 /usr/local/bin/muxsocks-test-http.py
Restart=always

[Install]
WantedBy=multi-user.target
EOF

    systemctl daemon-reload
    systemctl enable --now muxsocks-test-http.service
  SHELL
end
