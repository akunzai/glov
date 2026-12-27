# title: Docker
# hosts: archive.ubuntu.com security.ubuntu.com ports.ubuntu.com deb.debian.org security.debian.org
# Run by `glov vm harness install --with docker` as the guest user, with the hosts above allowed while it runs. It can
# run again. Images come from registries the owner allows; everything goes through the guest's egress proxy.
set -eu

# dockerd pulls through the guest's proxy. Written first, so it starts with it.
# https://docs.docker.com/engine/daemon/proxy/
sudo mkdir -p /etc/systemd/system/docker.service.d
sudo tee /etc/systemd/system/docker.service.d/glov-proxy.conf >/dev/null <<'EOF'
[Service]
Environment="HTTP_PROXY=http://127.0.0.1:3128" "HTTPS_PROXY=http://127.0.0.1:3128" "NO_PROXY=localhost,127.0.0.1,::1"
EOF

# Containers have a loopback of their own, so the proxy is relayed to the default bridge's address, which containers of
# every bridge network reach. It is the same proxy: the VM's allowlist holds for them too.
sudo tee /etc/systemd/system/glov-docker-proxy.service >/dev/null <<'EOF'
[Unit]
Description=glov egress proxy for containers
After=docker.service
Requires=docker.service

[Service]
ExecStart=/usr/bin/socat TCP-LISTEN:3128,bind=172.17.0.1,fork,reuseaddr TCP:127.0.0.1:3128
Restart=on-failure
RestartSec=1

[Install]
WantedBy=multi-user.target
EOF
sudo systemctl daemon-reload

if ! command -v dockerd >/dev/null || ! command -v docker >/dev/null || ! command -v socat >/dev/null || ! docker buildx version >/dev/null 2>&1 || ! docker compose version >/dev/null 2>&1; then
    sudo apt-get -q -o DPkg::Lock::Timeout=300 update
    packages="docker.io docker-buildx iptables socat"
    # Debian has the client in a package of its own.
    [ -z "$(apt-cache madison docker-cli)" ] || packages="$packages docker-cli"
    # Compose v2 is docker-compose-v2 in Ubuntu and docker-compose in Debian.
    if [ -n "$(apt-cache madison docker-compose-v2)" ]; then packages="$packages docker-compose-v2"; else packages="$packages docker-compose"; fi
    # shellcheck disable=SC2086 # a list of package names
    sudo DEBIAN_FRONTEND=noninteractive apt-get -q -y -o DPkg::Lock::Timeout=300 install --no-install-recommends $packages
fi
sudo systemctl enable --now docker.service glov-docker-proxy.service

# The client hands these to every container and build. A setting already there is kept.
# https://docs.docker.com/engine/cli/proxy/
python3 - <<'EOF'
import json, os, pathlib
path = pathlib.Path.home() / ".docker/config.json"
config = json.loads(path.read_text()) if path.exists() else {}
proxy = "http://172.17.0.1:3128"
config.setdefault("proxies", {}).setdefault("default", {"httpProxy": proxy, "httpsProxy": proxy, "noProxy": "localhost,127.0.0.1,::1"})
path.parent.mkdir(mode=0o700, exist_ok=True)
path.write_text(json.dumps(config, indent=2) + "\n")
EOF

sudo usermod -aG docker "$(id -un)"
sudo docker version --format 'Docker {{.Server.Version}}'
docker compose version
