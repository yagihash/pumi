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
# the Runner VM a bridge of its own if the host runs other instances. (With br_netfilter loaded, as docker does, they do
# pass them, and are dropped.) Nor the network the host is in where its addresses are public ones, such as the public
# address of its router.
#
# Settings, from the environment (sudo env BRIDGE=... sh deploy/host/firewall.sh). One that is not given is the one of
# the last run, which the first lines of the installed rules name (HOST_DNS= takes HOST_DNS away again).
#   BRIDGE    the bridge of Incus that the Runner VM is on (incusbr0)
#   HOST_DNS  one more IPv4 address where the VM may reach DNS: the one given to deploy/vm/provision.sh as HOST_DNS,
#             if it is not the bridge's own address (none)
#
# It writes /etc/pumi/host-firewall.nft, /etc/systemd/system/pumi-firewall.service, which loads the rules before the
# network comes up at boot, and a drop-in for nftables.service, which loads them again when that service flushed them.
# To take it all away again:
#   sudo rm /etc/systemd/system/nftables.service.d/pumi-firewall.conf
#   sudo systemctl disable --now pumi-firewall.service
#   sudo rm /etc/systemd/system/pumi-firewall.service /etc/pumi/host-firewall.nft && sudo systemctl daemon-reload
#
# `firewall.sh print` prints the rules and changes nothing (deploy/host/test.sh loads them in a network namespace).
# deploy/host/check-firewall.sh checks from the VM that they hold.
set -eu

# deploy/host/test.sh sets these three, to install into a directory of its own.
RULES="${RULES:-/etc/pumi/host-firewall.nft}"
UNIT="${UNIT:-/etc/systemd/system/pumi-firewall.service}"
DROPIN="${DROPIN:-/etc/systemd/system/nftables.service.d/pumi-firewall.conf}"

last() { sed -n "s/^# settings:.* $1=\\([^ ]*\\).*/\\1/p" "$RULES" 2>/dev/null || true; }
BRIDGE="${BRIDGE:-$(last BRIDGE)}"
BRIDGE="${BRIDGE:-incusbr0}"
HOST_DNS="${HOST_DNS-$(last HOST_DNS)}"

case "$BRIDGE" in
  *[!A-Za-z0-9_.-]* | '' | ????????????????*)
    echo "firewall.sh: BRIDGE must be the name of a network interface: $BRIDGE" >&2
    exit 2
    ;;
esac

if [ -n "$HOST_DNS" ] && ! printf '%s\n' "$HOST_DNS" | awk -F. '
  { ok = NF == 4 && NR == 1; for (i = 1; i <= NF; i++) if ($i !~ /^(0|[1-9][0-9]*)$/ || $i > 255) ok = 0 }
  END { exit !(ok && $1 > 0) }'; then
  echo "firewall.sh: HOST_DNS must be an IPv4 address: $HOST_DNS" >&2
  exit 2
fi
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
    # A source address that the host would not answer to over this bridge is forged: it could pass for a machine the host
    # talks to, or make the host answer to one.
    fib saddr . iif oif missing counter drop
    # Answers to what the host began from its address on the bridge, and errors about it. An error about another
    # connection of the host is not the VM's to report.
    fib daddr . iif type local ct state established,related accept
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
    fib saddr . iif oif missing counter drop
    ct state established accept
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
# On the interface of the network the host is in, the rules would keep everyone from the host, SSH included.
if [ ! -d "/sys/class/net/$BRIDGE/bridge" ] || ip route show default | grep -qw "dev $BRIDGE"; then
  echo "firewall.sh: $BRIDGE is not a bridge for instances only (it is no bridge, or the host's way out)" >&2
  exit 1
fi

umask 022
mkdir -p "$(dirname "$RULES")" "$(dirname "$DROPIN")"
rules > "$RULES.new"
# A file that does not load must not replace one that does.
"$NFT" -c -f "$RULES.new"
mv "$RULES.new" "$RULES"

# Like the nftables.service of the distributions: before the network, so that the rules are there before Incus starts
# the VM.
cat > "$UNIT" <<EOF
[Unit]
Description=pumi: the host's firewall for the Runner VM
Documentation=https://github.com/yagihash/pumi
DefaultDependencies=no
Wants=network-pre.target
Before=network-pre.target shutdown.target
Conflicts=shutdown.target
After=nftables.service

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
WantedBy=sysinit.target
EOF
# If the host has nftables.service and its file flushes the whole ruleset (or its stop does), the table goes too. The
# service then loads it again itself: this unit would not notice, as it is active already. A failure here does not fail
# that service.
cat > "$DROPIN" <<EOF
# Written by pumi's deploy/host/firewall.sh.
[Service]
ExecStartPost=-${NFT} -f ${RULES}
ExecReload=-${NFT} -f ${RULES}
ExecStopPost=-${NFT} -f ${RULES}
EOF
systemctl daemon-reload
systemctl enable pumi-firewall.service
# A reload replaces the table in one transaction; a restart would take it away for a moment.
systemctl reload-or-restart pumi-firewall.service

if grep -qs '^[[:space:]]*flush ruleset' /etc/nftables.conf; then
  echo "note: /etc/nftables.conf flushes the whole ruleset. The table is loaded again right after it, with a moment without"
  echo "      it in between; to have none, add this as the last line of that file: include \"$RULES\""
fi
echo "== check"
"$NFT" list table inet pumi_host
