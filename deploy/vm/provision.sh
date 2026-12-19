#!/bin/sh
# Prepares the Runner VM for pumi. Runs inside the VM as root, and can be run again (it changes only what is not done yet).
#
#   sudo incus init images:ubuntu/26.04/cloud pumi-runner --vm -c limits.cpu=4 -c limits.memory=10GiB \
#     -c security.secureboot=true -c boot.autostart=true -d root,size=40GiB
#   sudo incus start pumi-runner
#   sudo incus exec pumi-runner -- cloud-init status --wait
#   sudo incus exec pumi-runner -- sh < deploy/vm/provision.sh
#
# What it sets up:
#   - podman (crun, netavark), catatonit for --init, apparmor for the containers' profile, nftables
#   - netavark's firewall driver fixed to nftables (iptables is not installed)
#   - subordinate IDs for --userns=auto (a separate, unprivileged ID range per container)
#   - a firewall of the VM's own (table inet pumi_vm): containers reach neither the VM itself nor any non-public address,
#     except the DNS of incusbr0 (the VM's default gateway, found here; set HOST_DNS to give another). It is in addition to the host's firewall, which allows the VM out to public addresses only.
#   - the runner image, pulled
set -eu

# incusbr0 gets a random 10.x.y.1/24 when Incus is set up, and its dnsmasq answers DNS on that address: the VM's gateway.
HOST_DNS="${HOST_DNS:-$(ip -4 route show default | awk '{ print $3; exit }')}"
case "$HOST_DNS" in
  *[!0-9.]* | '')
    echo "provision.sh: cannot find the DNS of incusbr0 (the VM's default gateway); set HOST_DNS" >&2
    exit 1
    ;;
esac
echo "== containers may reach DNS at $HOST_DNS"
IMAGE="${IMAGE:-ghcr.io/actions/actions-runner:latest}"

export DEBIAN_FRONTEND=noninteractive
apt-get update -q
apt-get install -y -q --no-install-recommends podman catatonit nftables apparmor

mkdir -p /etc/containers/containers.conf.d
cat > /etc/containers/containers.conf.d/50-pumi.conf <<'EOF'
[network]
firewall_driver = "nftables"
EOF

for f in /etc/subuid /etc/subgid; do
  grep -q '^containers:' "$f" || echo 'containers:2147483647:2147483648' >> "$f"
done

cat > /etc/nftables.conf <<EOF
#!/usr/sbin/nft -f
# pumi-runner VM: keep job containers away from the VM itself and from non-public addresses.
# Only this table is replaced; netavark's own table (inet netavark) is left alone.
define HOST_DNS = ${HOST_DNS}
define NON_PUBLIC4 = { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.0.0.0/24, 192.168.0.0/16, 198.18.0.0/15, 224.0.0.0/4, 240.0.0.0/4 }

destroy table inet pumi_vm
table inet pumi_vm {
  chain input {
    type filter hook input priority filter; policy drop;
    ct state established,related accept
    ct state invalid drop
    iifname "lo" accept
    iifname "podman*" counter drop
    icmp type { destination-unreachable, time-exceeded, parameter-problem } accept
    udp sport 67 udp dport 68 accept
    limit rate 5/minute log prefix "pumi-vm-input-drop: "
  }
  chain forward {
    type filter hook forward priority filter; policy accept;
    iifname "podman*" ip daddr \$HOST_DNS meta l4proto { tcp, udp } th dport 53 accept
    iifname "podman*" ip daddr \$NON_PUBLIC4 counter drop
    iifname "podman*" meta nfproto ipv6 counter drop
  }
}
EOF

mkdir -p /etc/systemd/system/nftables.service.d
cat > /etc/systemd/system/nftables.service.d/override.conf <<'EOF'
[Service]
ExecStop=
ExecStop=/usr/sbin/nft destroy table inet pumi_vm
EOF
systemctl daemon-reload
nft -c -f /etc/nftables.conf
systemctl enable nftables
systemctl restart nftables

podman pull --quiet "$IMAGE" >/dev/null

echo "== check"
podman info --format 'network={{.Host.NetworkBackend}} runtime={{.Host.OCIRuntime.Name}} storage={{.Store.GraphDriverName}} seccomp={{.Host.Security.SECCOMPEnabled}} apparmor={{.Host.Security.AppArmorEnabled}}'
nft list tables
