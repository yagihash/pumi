#!/bin/sh
# Tests the host's firewall without a host: the rules of firewall.sh and check-firewall.sh, in network namespaces. Run
# it as root, from anywhere (CI runs it on a hosted runner):
#   sudo sh deploy/host/test.sh
#
# One namespace stands for the host, with a bridge named as Incus names it, forwarding, and a table that accepts
# whatever comes from the bridge and hides its addresses, as the table of Incus does. One stands for the Runner VM, on
# that bridge. One stands for the Internet, behind the host with a public address. Nothing outside these namespaces
# is changed.
#   1. Without the rules, check-firewall.sh EXPECT=open passes: the VM reaches all it probes, so the probes do tell.
#   2. With the rules, check-firewall.sh passes: the VM reaches DNS and the public address, and nothing else.
#   3. With the rules, DHCP still reaches the host (the VM would lose its address otherwise), and IPv6 is not forwarded.
#   4. With HOST_DNS, DNS at that address passes, and nothing else at it.
#   5. Loading the rules again keeps them. Forged source addresses and errors about connections of the host with others
#      do not pass; answers of the VM do.
#   6. firewall.sh installs the rules it prints and a unit that loads them (into a directory of the test's own, with a
#      stand-in for systemctl), and nothing when the bridge is not there.
# IPv6 is tested where the kernel has it; REQUIRE_IPV6=1 fails the test where it has not.
set -eu

dir="$(dirname "$(readlink -f "$0")")"
BRIDGE=incusbr0
H=pumi-fwtest-host
V=pumi-fwtest-vm
P=pumi-fwtest-pub
PUBLIC4=203.0.113.2
PUBLIC6=2001:db8:203::2
PUBLIC_PORT=8443
# A DNS server in the network the host is in, as HOST_DNS of provision.sh can name one.
LAN_DNS=192.168.203.2

die() {
  echo "test.sh: $*" >&2
  exit 1
}

[ "$(id -u)" -eq 0 ] || die "run as root"
for c in ip nft python3 sysctl; do
  command -v "$c" >/dev/null || die "$c is not found"
done

# The firewall of the VM and the one of the host keep the VM's containers and the VM away from the same addresses.
want="$(sed -n 's/^define NON_PUBLIC4 = //p' "$dir/../vm/provision.sh")"
got="$(sh "$dir/firewall.sh" print | sed -n 's/^define NON_PUBLIC4 = //p')"
if [ -z "$want" ] || [ "$want" != "$got" ]; then
  die "NON_PUBLIC4 of deploy/host/firewall.sh is not the one of deploy/vm/provision.sh:
  host: $got
  vm:   $want"
fi

h() { ip netns exec "$H" "$@"; }
v() { ip netns exec "$V" "$@"; }
p() { ip netns exec "$P" "$@"; }

tmp=''
# shellcheck disable=SC2329 # called by the trap
cleanup() {
  for ns in "$H" "$V" "$P" pumi-fwcheck; do
    for pid in $(ip netns pids "$ns" 2>/dev/null); do
      kill "$pid" 2>/dev/null || true
    done
    ip netns del "$ns" 2>/dev/null || true
  done
  if [ -n "$tmp" ]; then
    rm -rf "$tmp"
  fi
}
trap cleanup EXIT
trap 'exit 1' INT TERM
cleanup

for ns in "$H" "$V" "$P"; do
  ip netns add "$ns"
  ip -n "$ns" link set lo up
done
ipv6=no
if h test -e /proc/sys/net/ipv6/conf/all/forwarding; then
  ipv6=yes
  for ns in "$H" "$V" "$P"; do
    ip netns exec "$ns" sysctl -q -w net.ipv6.conf.all.disable_ipv6=0 net.ipv6.conf.default.disable_ipv6=0
  done
elif [ "${REQUIRE_IPV6:-}" = 1 ]; then
  die "the kernel has no IPv6, and REQUIRE_IPV6=1"
fi

h ip link add "$BRIDGE" type bridge
h ip link add vm0 type veth peer name eth0 netns "$V"
h ip link set vm0 master "$BRIDGE"
h ip link add pub0 type veth peer name eth0 netns "$P"
h ip addr add 10.203.0.1/24 dev "$BRIDGE"
h ip addr add 203.0.113.1/24 dev pub0
h ip addr add 192.168.203.1/24 dev pub0
v ip addr add 10.203.0.2/24 dev eth0
# DHCP always uses the same ports, so a probe from an address that sent one before is an answer in a connection the
# host knows, which passes whatever the rules say. Each DHCP probe has an address of its own.
for a in 11 12 13 14; do
  v ip addr add "10.203.0.$a/24" dev eth0
done
p ip addr add "$PUBLIC4/24" dev eth0
p ip addr add "$LAN_DNS/24" dev eth0
p ip addr add 10.99.0.2/24 dev eth0
p ip addr add 172.31.99.2/24 dev eth0
h ip addr add 10.99.0.1/24 dev pub0
h ip addr add 172.31.99.1/24 dev pub0
for l in "$BRIDGE" vm0 pub0; do
  h ip link set "$l" up
done
v ip link set eth0 up
p ip link set eth0 up
v ip route add default via 10.203.0.1
h ip route add default via "$LAN_DNS"
p ip route add 10.203.0.0/24 via 192.168.203.1
h sysctl -q -w net.ipv4.ip_forward=1
if [ "$ipv6" = yes ]; then
  # nodad: the addresses can be used at once.
  h ip -6 addr add fd42:203::1/64 dev "$BRIDGE" nodad
  h ip -6 addr add 2001:db8:203::1/64 dev pub0 nodad
  v ip -6 addr add fd42:203::2/64 dev eth0 nodad
  p ip -6 addr add "$PUBLIC6/64" dev eth0 nodad
  v ip -6 route add default via fd42:203::1
  h sysctl -q -w net.ipv6.conf.all.forwarding=1
fi

# What Incus adds on a host for its bridge: it accepts what comes from it, and hides the addresses behind the host's.
h nft -f - <<EOF
table inet incus {
  chain in.$BRIDGE {
    type filter hook input priority filter; policy accept;
    iifname "$BRIDGE" accept
  }
  chain fwd.$BRIDGE {
    type filter hook forward priority filter; policy accept;
    iifname "$BRIDGE" accept
    oifname "$BRIDGE" accept
  }
  chain pstrt.$BRIDGE {
    type nat hook postrouting priority srcnat; policy accept;
    ip saddr 10.203.0.0/24 ip daddr != 10.203.0.0/24 masquerade
    ip6 saddr fd42:203::/64 ip6 daddr != fd42:203::/64 masquerade
  }
}
EOF

# Listens at each <tcp|udp>,<address>,<port>: TCP sends "ok", UDP sends back what it got.
SERVER='
import socket, sys, threading
def tcp(s):
    while True:
        c, _ = s.accept()
        try:
            c.sendall(b"ok")
        except OSError:
            pass
        c.close()
def udp(s):
    while True:
        data, peer = s.recvfrom(512)
        s.sendto(data, peer)
for spec in sys.argv[1:]:
    kind, addr, port = spec.split(",")
    family = socket.AF_INET6 if ":" in addr else socket.AF_INET
    s = socket.socket(family, socket.SOCK_STREAM if kind == "tcp" else socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind((addr, int(port)))
    if kind == "tcp":
        s.listen()
    threading.Thread(target=tcp if kind == "tcp" else udp, args=(s,), daemon=True).start()
threading.Event().wait()
'

# forged <what>: sends a packet that only the forger of it, or a bystander, could send, and says whether it arrived.
# It runs in the host's namespace and enters the VM's or the Internet's for the sockets that belong there.
FORGED='
import os, socket, struct, sys
def enter(name):
    fd = os.open("/run/netns/" + name, os.O_RDONLY)
    os.setns(fd, os.CLONE_NEWNET)
    os.close(fd)
def checksum(b):
    b += b"\0" * (len(b) % 2)
    total = sum(struct.unpack("!%dH" % (len(b) // 2), b))
    total = (total >> 16) + (total & 0xFFFF)
    total += total >> 16
    return ~total & 0xFFFF
def ip4(src, dst, proto, body):
    head = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(body), 1, 0, 64, proto, 0, socket.inet_aton(src), socket.inet_aton(dst))
    return head[:10] + struct.pack("!H", checksum(head)) + head[12:] + body
def udp4(src, sport, dst, dport, data):
    return ip4(src, dst, 17, struct.pack("!HHHH", sport, dport, 8 + len(data), 0) + data)
what, host_ns, vm_ns, pub_ns, lan = sys.argv[1:]
host = "192.168.203.1"
raw_at = lambda: socket.socket(socket.AF_INET, socket.SOCK_RAW, socket.IPPROTO_RAW)
enter(vm_ns)
raw = raw_at()
if what == "reflection":
    enter(pub_ns)
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind((lan, 9999))
    raw.sendto(udp4(lan, 9999, "10.203.0.1", 53, b"pumi"), ("10.203.0.1", 0))
else:
    enter(host_ns)
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind((host, 0))
    s.connect((lan, 7777))
    port = s.getsockname()[1]
    # The other end keeps silent, so that nothing but the forged packet can arrive.
    enter(pub_ns)
    silent = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    silent.bind((lan, 7777))
    s.send(b"pumi")
    if what == "answer":
        raw.sendto(udp4(lan, 7777, host, port, b"forged"), (host, 0))
    else:
        icmp = struct.pack("!BBHI", 3, 3, 0, 0) + udp4(host, port, lan, 7777, b"pumi")
        icmp = icmp[:2] + struct.pack("!H", checksum(icmp)) + icmp[4:]
        raw.sendto(ip4("10.203.0.2", host, 1, icmp), (host, 0))
s.settimeout(2)
try:
    s.recv(64)
    print("open")
except ConnectionRefusedError:
    print("open")
except OSError:
    print("blocked")
'

# Prints open or blocked.
#   dhcp <address> <from>   a datagram from port 68 of <from> to port 67 of the address (255.255.255.255: to all),
#                           sent back
#   tcp <address> <port>
PROBE='
import socket, sys
try:
    if sys.argv[1] == "dhcp":
        u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        u.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        u.setsockopt(socket.SOL_SOCKET, socket.SO_BROADCAST, 1)
        u.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, b"eth0")
        u.bind((sys.argv[3], 68))
        u.settimeout(3)
        u.sendto(b"pumi", (sys.argv[2], 67))
        if u.recvfrom(16)[0] != b"pumi":
            raise OSError("no answer")
    else:
        socket.create_connection((sys.argv[2], int(sys.argv[3])), timeout=3).close()
    print("open")
except OSError:
    print("blocked")
'

# The host's DNS and DHCP at the bridge, as the dnsmasq of Incus, and the public address.
host_listeners="tcp,10.203.0.1,53 udp,10.203.0.1,53 udp,0.0.0.0,67 tcp,192.168.203.1,53"
pub_listeners="tcp,$PUBLIC4,$PUBLIC_PORT tcp,$LAN_DNS,53 tcp,$LAN_DNS,$PUBLIC_PORT tcp,10.99.0.2,$PUBLIC_PORT tcp,172.31.99.2,$PUBLIC_PORT"
if [ "$ipv6" = yes ]; then
  host_listeners="$host_listeners tcp,fd42:203::1,53"
  pub_listeners="$pub_listeners tcp,$PUBLIC6,$PUBLIC_PORT"
fi
# Started by a shell of their own, so that this one does not report them when cleanup stops them.
# shellcheck disable=SC2016,SC2086 # the inner shell expands "$0" and "$@"; one argument for each listener
h sh -c 'python3 -c "$0" "$@" </dev/null >/dev/null &' "$SERVER" $host_listeners
# shellcheck disable=SC2016,SC2086
p sh -c 'python3 -c "$0" "$@" </dev/null >/dev/null &' "$SERVER" $pub_listeners
# shellcheck disable=SC2016
v sh -c 'python3 -c "$0" "$@" </dev/null >/dev/null &' "$SERVER" "tcp,10.203.0.2,$PUBLIC_PORT"
i=0
until [ "$(h python3 -c "$PROBE" tcp 10.203.0.2 "$PUBLIC_PORT")" = open ] && [ "$(h python3 -c "$PROBE" tcp 10.203.0.1 53)" = open ] && [ "$(h python3 -c "$PROBE" tcp "$LAN_DNS" "$PUBLIC_PORT")" = open ]; do
  i=$((i + 1))
  [ "$i" -lt 20 ] || die "the listeners did not start"
  sleep 0.5
done

failed=0
check() { # EXPECT
  h env EXPECT="$1" BRIDGE="$BRIDGE" VM_EXEC="ip netns exec $V" PUBLIC_HOST="$PUBLIC4" PUBLIC_PORT="$PUBLIC_PORT" \
    sh "$dir/check-firewall.sh" || failed=1
}
probe() { # want kind address [port]
  want="$1"
  shift
  got="$(v python3 -c "$PROBE" "$@")"
  if [ "$got" = "$want" ]; then
    echo "ok    $* -> $got"
  else
    echo "FAIL  $* -> $got (want $want)"
    failed=1
  fi
}

# answers <h|p> <address> <port>: the host, or a machine behind it, begins a connection to the VM.
answers() {
  got="$("$1" python3 -c "$PROBE" tcp "$2" "$3")"
  if [ "$got" = open ]; then
    echo "ok    $1 to the VM -> $got"
  else
    echo "FAIL  $1 to the VM -> $got (want open)"
    failed=1
  fi
}
forged() { # want what
  got="$(h python3 -c "$FORGED" "$2" "$H" "$V" "$P" "$LAN_DNS")"
  if [ "$got" = "$1" ]; then
    echo "ok    forged $2 -> $got"
  else
    echo "FAIL  forged $2 -> $got (want $1)"
    failed=1
  fi
}

# forget makes the VM and the host look each other's link address up again, as after a boot: the rules must let that
# through too (IPv6 does it with ICMPv6, which passes them).
forget() {
  v ip neigh flush all
  h ip neigh flush all
}

echo "=== 1. without the rules, the VM reaches everything"
check open
probe open dhcp 10.203.0.1 10.203.0.11
probe open dhcp 255.255.255.255 10.203.0.12
probe open tcp "$LAN_DNS" 53
probe open tcp "$LAN_DNS" "$PUBLIC_PORT"
if [ "$ipv6" = yes ]; then
  probe open tcp "$PUBLIC6" "$PUBLIC_PORT"
fi

for a in 10.99.0.2 172.31.99.2; do
  probe open tcp "$a" "$PUBLIC_PORT"
done
for w in answer error reflection; do
  forged open "$w"
done

echo "=== 2. with the rules, the VM reaches DNS and the public address only"
sh "$dir/firewall.sh" print | h nft -f -
forget
check isolated

echo "=== 3. with the rules, DHCP reaches the host, and IPv6 is not forwarded"
probe open dhcp 10.203.0.1 10.203.0.13
probe open dhcp 255.255.255.255 10.203.0.14
probe blocked tcp "$LAN_DNS" 53
for a in 10.99.0.2 172.31.99.2; do
  probe blocked tcp "$a" "$PUBLIC_PORT"
done
if [ "$ipv6" = yes ]; then
  probe blocked tcp "$PUBLIC6" "$PUBLIC_PORT"
else
  echo "skip  IPv6: the kernel has none here"
fi

echo "=== 4. with HOST_DNS, DNS at that address passes, and nothing else at it"
HOST_DNS="$LAN_DNS" sh "$dir/firewall.sh" print | h nft -f -
probe open tcp "$LAN_DNS" 53
probe blocked tcp "$LAN_DNS" "$PUBLIC_PORT"
HOST_DNS=192.168.203.1 sh "$dir/firewall.sh" print | h nft -f -
probe open tcp 192.168.203.1 53

echo "=== 5. loading the rules again keeps them, and the counters tell what was dropped"
sh "$dir/firewall.sh" print | h nft -f -
forget
check isolated
probe blocked tcp "$LAN_DNS" 53
for w in answer error reflection; do
  forged blocked "$w"
done
answers h 10.203.0.2 "$PUBLIC_PORT"
answers p 10.203.0.2 "$PUBLIC_PORT"
h nft list table inet pumi_host

echo "=== 6. firewall.sh installs the rules it prints, and a unit that loads them"
tmp="$(mktemp -d)"
# Stands for systemd: it loads the rules as the unit does when it is started.
cat > "$tmp/systemctl" <<'EOF'
#!/bin/sh
case "$1" in
  daemon-reload | enable) ;;
  reload-or-restart)
    start="$(sed -n 's/^ExecStart=//p' "$UNIT")"
    [ -n "$start" ] || exit 1
    $start
    ;;
  *)
    echo "systemctl $*: not expected" >&2
    exit 1
    ;;
esac
EOF
chmod +x "$tmp/systemctl"
expect() { # what command...
  what="$1"
  shift
  if out="$("$@" 2>&1)"; then
    echo "ok    $what"
  else
    echo "FAIL  $what"
    printf '%s\n' "$out" | sed 's/^/      /'
    failed=1
  fi
}
install() { # BRIDGE
  h env PATH="$tmp:$PATH" RULES="$tmp/host-firewall.nft" UNIT="$tmp/pumi-firewall.service" \
    DROPIN="$tmp/dropin.conf" BRIDGE="$1" sh "$dir/firewall.sh"
}
# shellcheck disable=SC2329 # called by expect
refused() { ! install nosuchbr0 && [ ! -e "$tmp/host-firewall.nft" ] && [ ! -e "$tmp/pumi-firewall.service" ]; }
# shellcheck disable=SC2329 # called by expect
same() { sh "$dir/firewall.sh" print | cmp -s - "$tmp/host-firewall.nft"; }
h nft delete table inet pumi_host
expect "a bridge that is not there is refused, and nothing is written" refused
# shellcheck disable=SC2329 # called by expect
nobridge() { ! install pub0 && [ ! -e "$tmp/host-firewall.nft" ]; }
expect "an interface that is no bridge is refused" nobridge
expect "firewall.sh installs" install "$BRIDGE"
expect "the installed rules are the printed ones" same
expect "the unit loads the installed rules" grep -q "^ExecStart=.* -f $tmp/host-firewall.nft\$" "$tmp/pumi-firewall.service"
# shellcheck disable=SC2329 # called by expect
kept() {
  h env RULES="$tmp/kept.nft" BRIDGE=br-x HOST_DNS=192.0.2.1 sh "$dir/firewall.sh" print > "$tmp/first" &&
    cp "$tmp/first" "$tmp/kept.nft" && RULES="$tmp/kept.nft" sh "$dir/firewall.sh" print | cmp - "$tmp/first" &&
    RULES="$tmp/kept.nft" HOST_DNS='' sh "$dir/firewall.sh" print | grep -q "BRIDGE=br-x HOST_DNS=$"
}
expect "a run without settings takes those of the last" kept
# shellcheck disable=SC2329 # called by expect
badaddr() {
  for a in 8 0.0.0.0 01.02.03.04 1.2.3.4.5 1.2.3.256 '1.1.1.1 accept'; do
    if HOST_DNS="$a" sh "$dir/firewall.sh" print; then return 1; fi
  done
}
expect "a HOST_DNS that is no address is refused" badaddr
expect "the rules are loaded" h nft list table inet pumi_host
if command -v systemd-analyze >/dev/null; then
  # Only the unit itself counts, not the units of this machine that systemd reads with it.
  expect "systemd takes the unit" systemd-analyze verify --recursive-errors=no "$tmp/pumi-firewall.service"
else
  echo "skip  systemd-analyze is not here"
fi
probe blocked tcp "$LAN_DNS" 53

if [ "$failed" -ne 0 ]; then
  die "FAILED"
fi
echo "test.sh: passed"
