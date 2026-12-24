#!/bin/sh
# The host's firewall for the Runner VM. Run it as root on the host (it can be run again):
#   sudo sh deploy/host/firewall.sh
#
# The Runner VM is where jobs run, and a job that breaks out of its container is root in it. Whatever the VM sends
# arrives on the host at the bridge of Incus, and this keeps it there:
#   - for the host itself: DHCP, and DNS at the bridge's own address. Nothing else, at none of the host's addresses.
#   - to forward: public IPv4 addresses only, so not the network the host is in. No IPv6: the IPv6 addresses of the
#     machines next to the host are global ones, which no list of prefixes tells from the Internet's. It is refused
#     rather than dropped, so that programs in the VM go on with IPv4 at once.
# The host reaches the VM through incus exec, which does not use the network.
#
# The rules are a table of their own, inet pumi_host, next to whatever else the host has (the table of Incus, ufw,
# docker): a packet that any table drops is dropped, so no rule elsewhere opens what this closes, and this opens
# nothing that is closed elsewhere. They name the bridge, not the VM, so they hold for every instance on it, the VM
# that deploy/vm/rebuild.sh builds beside the old one included.
#
# Not covered: other instances on the same bridge. Frames between two ports of a bridge do not pass these rules; give
# the Runner VM a bridge of its own if the host runs other instances.
#
# Settings, from the environment (sudo env BRIDGE=... sh deploy/host/firewall.sh). They are not kept from one run to
# the next: give them each time. The first lines of the installed rules name the ones of the last run.
#   BRIDGE    the bridge of Incus that the Runner VM is on (incusbr0)
#   HOST_DNS  one more IPv4 address where the VM may reach DNS: the one given to deploy/vm/provision.sh as HOST_DNS,
#             if it is not the bridge's own address (none)
#
# It writes /etc/pumi/host-firewall.nft and /etc/systemd/system/pumi-firewall.service, which loads the rules before the
# network comes up at boot. To take it all away again:
#   sudo systemctl disable --now pumi-firewall.service
#   sudo rm /etc/systemd/system/pumi-firewall.service /etc/pumi/host-firewall.nft && sudo systemctl daemon-reload
#
# `firewall.sh print` prints the rules and changes nothing (deploy/host/test.sh loads them in a network namespace).
# deploy/host/check-firewall.sh checks from the VM that they hold.
set -eu

BRIDGE="${BRIDGE:-incusbr0}"
HOST_DNS="${HOST_DNS:-}"
# deploy/host/test.sh sets these two, to install into a directory of its own.
RULES="${RULES:-/etc/pumi/host-firewall.nft}"
UNIT="${UNIT:-/etc/systemd/system/pumi-firewall.service}"

case "$BRIDGE" in
  *[!A-Za-z0-9_.-]* | '' | ????????????????*)
    echo "firewall.sh: BRIDGE must be the name of a network interface: $BRIDGE" >&2
    exit 2
    ;;
esac

case "$HOST_DNS" in
  *[!0-9.]*)
    echo "firewall.sh: HOST_DNS must be an IPv4 address: $HOST_DNS" >&2
    exit 2
    ;;
esac
# With HOST_DNS, DNS at that address passes too, whether it is an address of the host or one behind it.
dns_rule='# HOST_DNS is not set: DNS at no other address.'
if [ -n "$HOST_DNS" ]; then
  dns_rule="ip daddr $HOST_DNS meta l4proto { tcp, udp } th dport 53 accept"
fi

# The same addresses as NON_PUBLIC4 of deploy/vm/provision.sh: keep the two lists the same.
rules() {
  cat <<EOF
#!/usr/sbin/nft -f
# Written by pumi's deploy/host/firewall.sh; see the comment there. Do not edit: run firewall.sh again, with these
# settings: BRIDGE=${BRIDGE} HOST_DNS=${HOST_DNS}
define VM_BRIDGE = "${BRIDGE}"
define NON_PUBLIC4 = { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.0.0.0/24, 192.168.0.0/16, 198.18.0.0/15, 224.0.0.0/4, 240.0.0.0/4 }

# Replaces the table in one transaction: there is no moment without it. (destroy table would do, but an older nft or
# kernel on the host does not know it.)
table inet pumi_host
delete table inet pumi_host
table inet pumi_host {
  chain input {
    type filter hook input priority filter; policy accept;
    iifname \$VM_BRIDGE jump vm_to_host
  }
  chain forward {
    type filter hook forward priority filter; policy accept;
    iifname \$VM_BRIDGE jump vm_to_others
  }

  # From the Runner VM to the host itself.
  chain vm_to_host {
    # Answers to what the host began.
    ct state established,related accept
    udp sport 68 udp dport 67 accept
    udp sport 546 udp dport 547 accept
    # DNS at the address the bridge has, not at another address of the host.
    fib daddr . iif type local meta l4proto { tcp, udp } th dport 53 accept
    ${dns_rule}
    # IPv6 finds the host's link address with these, as IPv4 does with ARP, which does not pass here.
    icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } accept
    counter drop
  }

  # From the Runner VM to anything else, through the host.
  chain vm_to_others {
    ct state established,related accept
    ${dns_rule}
    ip daddr \$NON_PUBLIC4 counter drop
    meta nfproto ipv6 counter reject with icmpv6 type admin-prohibited
  }
}
EOF
}

case "${1:-install}" in
  print)
    rules
    exit 0
    ;;
  install) ;;
  *)
    echo "usage: firewall.sh [print]" >&2
    exit 2
    ;;
esac

if [ "$(id -u)" -ne 0 ]; then
  echo "firewall.sh: run as root" >&2
  exit 1
fi
NFT="$(command -v nft)" || {
  echo "firewall.sh: nft is not found; install nftables" >&2
  exit 1
}
if ! ip link show dev "$BRIDGE" >/dev/null 2>&1; then
  echo "firewall.sh: no interface $BRIDGE on this host; set BRIDGE to the bridge of the Runner VM (incus network list)" >&2
  exit 1
fi

umask 022
mkdir -p "$(dirname "$RULES")"
rules > "$RULES.new"
# A file that does not load must not replace one that does.
"$NFT" -c -f "$RULES.new"
mv "$RULES.new" "$RULES"

# Like the nftables.service of the distributions: before the network, so that the rules are there before Incus starts
# the VM. If the host has nftables.service and its file flushes the whole ruleset, starting or reloading that service
# takes this table away too: this unit is then started or reloaded after it, which loads the table again.
cat > "$UNIT" <<EOF
[Unit]
Description=pumi: the host's firewall for the Runner VM
Documentation=https://github.com/yagihash/pumi
DefaultDependencies=no
Wants=network-pre.target
Before=network-pre.target shutdown.target
Conflicts=shutdown.target
After=nftables.service
PartOf=nftables.service
ReloadPropagatedFrom=nftables.service

[Service]
Type=oneshot
RemainAfterExit=yes
StandardInput=null
ProtectSystem=full
ProtectHome=true
ExecStart=${NFT} -f ${RULES}
ExecReload=${NFT} -f ${RULES}
ExecStop=-${NFT} delete table inet pumi_host

[Install]
WantedBy=sysinit.target nftables.service
EOF
systemctl daemon-reload
systemctl enable pumi-firewall.service
# A reload replaces the table in one transaction; a restart would take it away for a moment.
systemctl reload-or-restart pumi-firewall.service

echo "== check"
"$NFT" list table inet pumi_host
