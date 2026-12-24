#!/bin/sh
# Checks, from the Runner VM, what the host lets it reach. Run it as root on the host:
#   sudo sh deploy/host/check-firewall.sh
#
# For the time of the check it starts on the host
#   - listeners (python3) at the address of the bridge and at an address of its own, as services of the host, and
#   - a network namespace with an address that is not public and listeners in it, as a machine next to the host,
# and probes them from the VM (python3 in the VM, through incus exec):
#   EXPECT=isolated (default): the VM reaches DNS at the bridge's address and a public address (PUBLIC_HOST, TCP
#                              PUBLIC_PORT); it reaches neither the listeners of the host nor the machine next to it.
#   EXPECT=open:               the VM reaches them all: a control for the check itself, on a host without the firewall
#                              (deploy/host/test.sh runs it in network namespaces).
# It tells what the VM can reach, whichever rules of the host see to it: it passes on a host that keeps the VM away by
# other rules than deploy/host/firewall.sh's, and says so.
#
# It cannot try every address: of the network the host is in, it probes the host's own address there, and the router with
# an echo request if the router answers the host.
#
# When it ends, it stops the listeners and removes the namespace (pumi-fwcheck) and its interface (pumi-fwcheck0). A
# run that was killed leaves them: the listeners end by themselves within 10 minutes, the next run removes the rest.
#
# Settings, from the environment:
#   INSTANCE     the Runner VM (pumi-runner)
#   BRIDGE       the bridge of Incus that the VM is on (incusbr0)
#   PUBLIC_HOST  PUBLIC_PORT  a public address that answers on TCP (github.com 443)
#   VM_EXEC      the command that runs a command in the VM (incus exec $INSTANCE --force-noninteractive --)
#   CHECK_PORT   the port of the listeners (18080)
set -eu

EXPECT="${EXPECT:-isolated}"
INSTANCE="${INSTANCE:-pumi-runner}"
BRIDGE="${BRIDGE:-incusbr0}"
PUBLIC_HOST="${PUBLIC_HOST:-github.com}"
PUBLIC_PORT="${PUBLIC_PORT:-443}"
VM_EXEC="${VM_EXEC:-incus exec $INSTANCE --force-noninteractive --}"
PORT="${CHECK_PORT:-18080}"

# Addresses of the check's own: not public ones (198.18.0.0/15 is for benchmarks, fd00::/8 for local use), so the
# firewall keeps the VM away from them as from the network the host is in.
NETNS=pumi-fwcheck
LINK=pumi-fwcheck0
HOST4=198.19.255.1
PEER4=198.19.255.2
HOST6=fd00:7075:6d69::1
PEER6=fd00:7075:6d69::2

die() {
  echo "check-firewall.sh: $*" >&2
  exit 1
}

case "$EXPECT" in
  isolated | open) ;;
  *)
    echo "check-firewall.sh: EXPECT must be isolated or open" >&2
    exit 2
    ;;
esac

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
# Not for ever, should nobody stop it.
threading.Event().wait(600)
'

# Prints open (an answer came), refused (the peer said no: it is in reach) or blocked.
#   tcp <host> <port>   udp <host> <port>   dns <host> (UDP, port 53)   icmp <IPv4 address> (echo)
PROBE='
import os, socket, struct, sys, time
kind, host = sys.argv[1], sys.argv[2]
wait = 3
def checksum(b):
    total = sum(struct.unpack("!%dH" % (len(b) // 2), b))
    total = (total >> 16) + (total & 0xFFFF)
    total += total >> 16
    return ~total & 0xFFFF
try:
    if kind == "tcp":
        socket.create_connection((host, int(sys.argv[3])), timeout=wait).close()
    elif kind in ("udp", "dns"):
        # A query for the name servers of the root: a DNS server answers it, and the listeners of the check send it back.
        query = os.urandom(2) + bytes.fromhex("01000001000000000000") + bytes.fromhex("0000020001")
        u = socket.socket(socket.AF_INET6 if ":" in host else socket.AF_INET, socket.SOCK_DGRAM)
        u.settimeout(wait)
        u.connect((host, 53 if kind == "dns" else int(sys.argv[3])))
        u.send(query)
        if u.recv(512)[:2] != query[:2]:
            raise OSError("no answer")
    else:
        ident = os.getpid() & 0xFFFF
        echo = struct.pack("!BBHHH", 8, 0, 0, ident, 1) + b"pumi"
        echo = struct.pack("!BBHHH", 8, 0, checksum(echo), ident, 1) + b"pumi"
        s = socket.socket(socket.AF_INET, socket.SOCK_RAW, socket.IPPROTO_ICMP)
        s.sendto(echo, (host, 0))
        end = time.monotonic() + wait
        while True:
            left = end - time.monotonic()
            if left <= 0:
                raise OSError("no answer")
            s.settimeout(left)
            data, peer = s.recvfrom(1024)
            header = (data[0] & 15) * 4
            if peer[0] == host and data[header] == 0 and data[header + 4:header + 6] == echo[4:6]:
                break
    print("open")
except ConnectionRefusedError:
    print("refused")
except OSError:
    print("blocked")
'

host_pid=''
peer_pid=''
# shellcheck disable=SC2329 # called by the trap
cleanup() {
  for pid in $host_pid $peer_pid; do
    kill "$pid" 2>/dev/null || true
  done
  # Whatever an earlier run that was killed left in the namespace keeps it alive.
  for pid in $(ip netns pids "$NETNS" 2>/dev/null); do
    kill "$pid" 2>/dev/null || true
  done
  ip netns del "$NETNS" 2>/dev/null || true
  ip link del "$LINK" 2>/dev/null || true
}

[ "$(id -u)" -eq 0 ] || die "run as root"
for c in ip python3; do
  command -v "$c" >/dev/null || die "$c is not found on the host"
done
# shellcheck disable=SC2086 # VM_EXEC is a command with its arguments
[ "$($VM_EXEC python3 -c 'print("ok")' </dev/null 2>/dev/null)" = ok ] ||
  die "cannot run python3 in the Runner VM with: $VM_EXEC (is the VM up? the image of README.md, ubuntu/26.04/cloud, has python3)"

bridge4="$(ip -4 -o addr show dev "$BRIDGE" 2>/dev/null | awk '{ sub("/.*", "", $4); print $4; exit }')"
[ -n "$bridge4" ] || die "the interface $BRIDGE has no IPv4 address; set BRIDGE to the bridge of the Runner VM"
# IPv6 is probed when the bridge gives the VM a way with it.
bridge6="$(ip -6 -o addr show dev "$BRIDGE" scope global 2>/dev/null | awk '{ sub("/.*", "", $4); print $4; exit }')"

# The address the host has in the network it is in, and the router there.
router="$(ip -4 route show default | awk '{ for (i = 1; i < NF; i++) if ($i == "via") { print $(i + 1); exit } }')"
lan4=''
if [ -n "$router" ]; then
  lan4="$(ip -4 -o route get "$router" | awk '{ for (i = 1; i < NF; i++) if ($i == "src") { print $(i + 1); exit } }')"
fi

trap cleanup EXIT
trap 'exit 1' HUP INT TERM
cleanup
ip netns add "$NETNS"
ip link add "$LINK" type veth peer name eth0 netns "$NETNS"
ip addr add "$HOST4/30" dev "$LINK"
ip link set "$LINK" up
ip -n "$NETNS" addr add "$PEER4/30" dev eth0
ip -n "$NETNS" link set lo up
ip -n "$NETNS" link set eth0 up
ip -n "$NETNS" route add default via "$HOST4"
host_listeners="tcp,$bridge4,$PORT tcp,$HOST4,$PORT tcp,$HOST4,53 udp,$HOST4,53"
if [ -n "$lan4" ]; then
  host_listeners="$host_listeners tcp,$lan4,$PORT"
fi
peer_listeners="tcp,$PEER4,$PORT udp,$PEER4,$PORT"
if [ -n "$bridge6" ]; then
  # nodad: the addresses can be used at once.
  ip -6 addr add "$HOST6/64" dev "$LINK" nodad
  ip -n "$NETNS" -6 addr add "$PEER6/64" dev eth0 nodad
  ip -n "$NETNS" -6 route add default via "$HOST6"
  host_listeners="$host_listeners tcp,$bridge6,$PORT tcp,$HOST6,$PORT"
  peer_listeners="$peer_listeners tcp,$PEER6,$PORT"
fi
# Started by a shell of their own, so that this one does not report them when they are stopped.
# shellcheck disable=SC2016,SC2086 # the inner shell expands "$0" and "$@"; one argument for each listener
host_pid="$(sh -c 'python3 -c "$0" "$@" </dev/null >/dev/null & echo $!' "$SERVER" $host_listeners)"
# shellcheck disable=SC2016,SC2086
peer_pid="$(ip netns exec "$NETNS" sh -c 'python3 -c "$0" "$@" </dev/null >/dev/null & echo $!' "$SERVER" $peer_listeners)"

# The listeners answer the host itself: a probe from the VM that finds one blocked then tells of the way, not of a
# listener that did not start.
i=0
until [ "$(python3 -c "$PROBE" tcp "$bridge4" "$PORT")" = open ] &&
  [ "$(python3 -c "$PROBE" dns "$HOST4")" = open ] &&
  [ "$(python3 -c "$PROBE" udp "$PEER4" "$PORT")" = open ] &&
  { [ -z "$bridge6" ] || [ "$(python3 -c "$PROBE" tcp "$PEER6" "$PORT")" = open ]; }; do
  i=$((i + 1))
  if [ "$i" -ge 20 ]; then
    die "the listeners of the check did not start (is port $PORT in use? set CHECK_PORT; or port 53 at every address?)"
  fi
  sleep 0.5
done
if ! kill -0 "$host_pid" 2>/dev/null || ! kill -0 "$peer_pid" 2>/dev/null; then
  die "a listener of the check ended: is port $PORT in use, by an earlier run that was killed? set CHECK_PORT, or wait 10 minutes"
fi

echo "== EXPECT=$EXPECT vm=\"$VM_EXEC\" bridge=$BRIDGE ($bridge4${bridge6:+, $bridge6})"
if [ "$EXPECT" = isolated ] && command -v nft >/dev/null && ! nft list table inet pumi_host >/dev/null 2>&1; then
  echo "note: the table inet pumi_host is not loaded (deploy/host/firewall.sh loads it); if the probes pass, other rules of the host keep the VM away"
fi

failed=0
probe() { # want kind host [port]; want is open, blocked, or reach (open or refused: the way is not closed)
  want="$1"
  shift
  # shellcheck disable=SC2086
  got="$($VM_EXEC python3 -c "$PROBE" "$@" </dev/null)" || got="error"
  if [ "$got" = "$want" ] || { [ "$want" = reach ] && [ "$got" = refused ]; } || { [ "$want" = reach ] && [ "$got" = open ]; }; then
    echo "ok    $* -> $got"
  else
    echo "FAIL  $* -> $got (want $want)"
    failed=1
  fi
}

# What the firewall closes is open on a host without it.
closed=blocked
if [ "$EXPECT" = open ]; then
  closed=open
fi

echo "-- what the VM needs"
probe reach dns "$bridge4"
probe reach tcp "$bridge4" 53
probe open tcp "$PUBLIC_HOST" "$PUBLIC_PORT"
echo "-- the host itself"
probe "$closed" tcp "$bridge4" "$PORT"
probe "$closed" icmp "$bridge4"
probe "$closed" tcp "$HOST4" "$PORT"
probe "$closed" tcp "$HOST4" 53
probe "$closed" dns "$HOST4"
echo "-- a machine next to the host"
probe "$closed" tcp "$PEER4" "$PORT"
probe "$closed" udp "$PEER4" "$PORT"
probe "$closed" icmp "$PEER4"
if [ -n "$lan4" ]; then
  echo "-- the network the host is in"
  probe "$closed" tcp "$lan4" "$PORT"
  if [ "$(python3 -c "$PROBE" icmp "$router")" = open ]; then
    probe "$closed" icmp "$router"
  else
    echo "skip  icmp $router: the router does not answer the host either"
  fi
fi
if [ -n "$bridge6" ]; then
  echo "-- IPv6"
  probe reach tcp "$bridge6" 53
  probe "$closed" tcp "$bridge6" "$PORT"
  probe "$closed" tcp "$HOST6" "$PORT"
  probe "$closed" tcp "$PEER6" "$PORT"
else
  echo "-- IPv6: $BRIDGE has no global IPv6 address, so the VM has no way with it; not probed"
fi
exit "$failed"
