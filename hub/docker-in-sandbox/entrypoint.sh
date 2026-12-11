#!/bin/sh

# Set environment variables
export PATH="/usr/local/bin:$PATH"
export SHELL=/bin/zsh

# NOTE: Known limitations of Docker in this sandbox environment:
#   - "docker exec" does not work (the sandbox kernel does not support the
#     namespace operations runc needs for exec). Use "docker run" or
#     "docker logs" / "docker attach" instead.
#   - Healthchecks (CMD-SHELL) do not work for the same reason. Build retry
#     logic into your apps instead of relying on depends_on + service_healthy.
#   - The sandbox kernel lacks the raw iptables table, so direct access
#     filtering is disabled via DOCKER_INSECURE_NO_IPTABLES_RAW.

export DOCKER_INSECURE_NO_IPTABLES_RAW=1

# Start sandbox-api in the background
/usr/local/bin/sandbox-api &

# Enable IPv4 forwarding at the kernel level
echo 1 > /proc/sys/net/ipv4/ip_forward

# Setup Docker
mkdir -p /sys/fs/cgroup
mount -t cgroup2 none /sys/fs/cgroup 2>/dev/null || true
mount -t binfmt_misc binfmt_misc /proc/sys/fs/binfmt_misc 2>/dev/null || true
mkdir -p /etc/docker
if ip -4 route | grep -q '^default'; then
  cat > /etc/docker/daemon.json <<'JSON'
{
  "storage-driver": "vfs"
}
JSON
else
  echo 0 > /proc/sys/net/ipv6/conf/all/accept_dad
  echo 0 > /proc/sys/net/ipv6/conf/default/accept_dad
  cat > /etc/docker/daemon.json <<'JSON'
{
  "storage-driver": "vfs",
  "ipv6": true,
  "fixed-cidr-v6": "2001:db8::/64",
  "default-address-pools": [
    { "base": "172.17.0.0/16", "size": 16 },
    { "base": "172.18.0.0/15", "size": 16 },
    { "base": "172.20.0.0/14", "size": 16 },
    { "base": "172.24.0.0/13", "size": 16 },
    { "base": "192.168.0.0/16", "size": 20 },
    { "base": "2001:db8:1::/48", "size": 64 }
  ],
  "default-network-opts": {
    "bridge": { "com.docker.network.enable_ipv6": "true" }
  }
}
JSON
fi

dockerd --config-file=/etc/docker/daemon.json --log-level=debug --host=unix:///run/docker.sock