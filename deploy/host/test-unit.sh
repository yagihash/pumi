#!/bin/sh
# Tests what firewall.sh installs under systemd: the table is there after each way nftables.service can flush it. It
# changes the machine it runs on (it replaces /etc/nftables.conf and flushes its rules), so only run it on one that is
# thrown away afterwards, as CI does:
#   sudo env DISPOSABLE=1 sh deploy/host/test-unit.sh
set -eu

dir="$(dirname "$(readlink -f "$0")")"
if [ "${DISPOSABLE:-}" != 1 ]; then
  echo "test-unit.sh: this replaces the machine's firewall; set DISPOSABLE=1 on a machine that is thrown away" >&2
  exit 2
fi

failed=0
loaded() { # what
  if nft list table inet pumi_host >/dev/null 2>&1; then
    echo "ok    $1"
  else
    echo "FAIL  $1: the table is gone"
    failed=1
  fi
}

ip link show dev incusbr0 >/dev/null 2>&1 || ip link add incusbr0 type bridge
printf '#!/usr/sbin/nft -f\nflush ruleset\n' > /etc/nftables.conf
systemctl stop nftables.service
sh "$dir/firewall.sh" >/dev/null
loaded "installed"
for verb in start reload restart stop start; do
  systemctl "$verb" nftables.service
  loaded "systemctl $verb nftables"
done
systemctl restart pumi-firewall.service
loaded "systemctl restart pumi-firewall"
sh "$dir/firewall.sh" >/dev/null
loaded "installed again"

# As README.md says to take it away.
rm /etc/systemd/system/nftables.service.d/pumi-firewall.conf
systemctl disable --now pumi-firewall.service
rm /etc/systemd/system/pumi-firewall.service /etc/pumi/host-firewall.nft
systemctl daemon-reload
if nft list table inet pumi_host >/dev/null 2>&1; then
  echo "FAIL  taken away: the table is still there"
  failed=1
else
  echo "ok    taken away"
fi
systemctl restart nftables.service
exit "$failed"
