#!/bin/sh
set -eu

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

# Frames between two ports of one bridge never reach the inet forward hook (no br_netfilter), so containers on podman0
# would reach each other. Drop every frame bridged from one port to another; frames to the bridge itself (the VM, and
# through it DNS and the Internet) take the input path and are left to the table above.
destroy table bridge pumi_vm_bridge
table bridge pumi_vm_bridge {
  chain forward {
    type filter hook forward priority filter; policy accept;
    meta ibrname "podman*" counter drop
  }
}
EOF

mkdir -p /etc/systemd/system/nftables.service.d
cat > /etc/systemd/system/nftables.service.d/override.conf <<'EOF'
[Service]
ExecStop=
ExecStop=/usr/sbin/nft destroy table inet pumi_vm
ExecStop=/usr/sbin/nft destroy table bridge pumi_vm_bridge
EOF
systemctl daemon-reload
nft -c -f /etc/nftables.conf
systemctl enable nftables
systemctl restart nftables

# The runner image prints its diagnostic log to stdout, and podman sends it to the journal, with the payloads of the
# jobs' events. Keep it on disk for 7 days for debugging, no longer. MaxRetentionSec removes whole files, so a file holds
# one day; SystemMaxUse (which applies to persistent storage only) keeps 7 days from filling the disk.
mkdir -p /etc/systemd/journald.conf.d
cat > /etc/systemd/journald.conf.d/50-pumi.conf <<'EOF'
[Journal]
Storage=persistent
MaxRetentionSec=7day
MaxFileSec=1day
SystemMaxUse=2G
EOF
systemctl restart systemd-journald

podman pull --quiet "$IMAGE" >/dev/null

echo "== check"
podman info --format 'network={{.Host.NetworkBackend}} runtime={{.Host.OCIRuntime.Name}} storage={{.Store.GraphDriverName}} seccomp={{.Host.Security.SECCOMPEnabled}} apparmor={{.Host.Security.AppArmorEnabled}}'
nft list tables
journalctl --disk-usage
