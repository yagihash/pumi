#!/bin/sh
# Checks the network of the containers in the Runner VM. Run it as root where provision.sh ran:
#   sudo incus exec pumi-runner -- sh < deploy/vm/check-isolation.sh
#
# It starts two containers on podman's default network, as pumi starts runners, and probes from one:
#   EXPECT=isolated (default): the other container (TCP, UDP, ICMP) and the VM are out of reach; DNS and a public
#                              address (PUBLIC_HOST, TCP 443) are in reach.
#   EXPECT=open:               the other container is in reach (TCP, UDP, ICMP), a control for the check itself.
# The probing container has CAP_NET_RAW to send ICMP, more than a runner has.
set -eu

EXPECT="${EXPECT:-isolated}"
CHECK_IMAGE="${CHECK_IMAGE:-docker.io/library/python:3.13-alpine}"
PUBLIC_HOST="${PUBLIC_HOST:-github.com}"
case "$EXPECT" in
  isolated | open) ;;
  *)
    echo "check-isolation.sh: EXPECT must be isolated or open" >&2
    exit 2
    ;;
esac

server="pumi-check-server-$$"
client="pumi-check-client-$$"
# shellcheck disable=SC2329 # called by the trap
cleanup() {
  podman rm --force --ignore --time 0 "$server" "$client" >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 1' INT TERM

SERVER='
import socket, threading
def tcp():
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("", 8080))
    s.listen()
    while True:
        c, _ = s.accept()
        c.sendall(b"ok")
        c.close()
def udp():
    u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    u.bind(("", 8081))
    while True:
        _, a = u.recvfrom(64)
        u.sendto(b"ok", a)
threading.Thread(target=udp, daemon=True).start()
tcp()
'

# Prints open (an answer came), refused (the peer said no: it is in reach) or blocked.
PROBE='
import socket, sys
kind, host = sys.argv[1], sys.argv[2]
try:
    if kind == "dns":
        socket.getaddrinfo(host, 443)
    elif kind == "tcp":
        socket.create_connection((host, int(sys.argv[3])), timeout=3).close()
    else:
        u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        u.settimeout(3)
        u.connect((host, int(sys.argv[3])))
        u.send(b"hi")
        if u.recv(2) != b"ok":
            raise OSError("no answer")
    print("open")
except ConnectionRefusedError:
    print("refused")
except OSError:
    print("blocked")
'

# The whole check is a function, so that a shell reading this script from stdin has read it all before podman runs.
main() {
  run_opts="--userns=auto --cap-drop=all --security-opt=no-new-privileges --pull=missing"
  # shellcheck disable=SC2086
  podman run --detach --rm --name "$server" $run_opts "$CHECK_IMAGE" python3 -c "$SERVER" >/dev/null
  # shellcheck disable=SC2086
  podman run --detach --rm --name "$client" $run_opts --cap-add=NET_RAW "$CHECK_IMAGE" sleep 600 >/dev/null

  server_ip="$(podman inspect --format '{{.NetworkSettings.IPAddress}}' "$server")"
  gateway="$(podman network inspect podman --format '{{range .Subnets}}{{.Gateway}}{{end}}')"
  echo "== EXPECT=$EXPECT server=$server_ip gateway=$gateway"

  i=0
  until [ "$(podman exec "$server" python3 -c "$PROBE" tcp 127.0.0.1 8080)" = open ]; do
    i=$((i + 1))
    if [ "$i" -ge 30 ]; then
      echo "check-isolation.sh: the server did not start" >&2
      exit 1
    fi
    sleep 1
  done

  failed=0
  probe() { # want kind host [port]
    want="$1"
    shift
    if [ "$1" = icmp ]; then
      if podman exec "$client" ping -c 2 -W 2 "$2" >/dev/null 2>&1; then got=open; else got=blocked; fi
    else
      got="$(podman exec "$client" python3 -c "$PROBE" "$@")"
    fi
    if [ "$got" = "$want" ]; then
      echo "ok    $* -> $got"
    else
      echo "FAIL  $* -> $got (want $want)"
      failed=1
    fi
  }

  if [ "$EXPECT" = open ]; then
    probe open tcp "$server_ip" 8080
    probe open udp "$server_ip" 8081
    probe open icmp "$server_ip"
  else
    probe blocked tcp "$server_ip" 8080
    probe blocked udp "$server_ip" 8081
    probe blocked icmp "$server_ip"
    probe blocked tcp "$gateway" 9
    probe blocked icmp "$gateway"
    probe open dns "$PUBLIC_HOST"
    probe open tcp "$PUBLIC_HOST" 443
  fi
  exit "$failed"
}

main </dev/null
