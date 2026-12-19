#!/bin/sh
# Checks a runner image as pumi runs it: every command of the image works, the user is runner (uid 1001) with no sudo, and
# the base's user, working directory, environment, entrypoint, command and /home/runner/run.sh are kept.
#
#   images/runner/test.sh <image> <base image>
#
# ENGINE (docker) runs the containers.
set -eu

IMAGE="$1"
BASE="$2"
ENGINE="${ENGINE:-docker}"

# The options of pumi's podman run (internal/podman/podman.go) that docker has too.
run() {
  "$ENGINE" run --rm --init --cap-drop=all --security-opt=no-new-privileges --user runner \
    --env ACTIONS_RUNNER_INPUT_JITCONFIG=unused "$IMAGE" "$@"
}

echo "== the image's configuration is the base's"
conf='{{json .Config.User}} {{json .Config.WorkingDir}} {{json .Config.Env}} {{json .Config.Entrypoint}} {{json .Config.Cmd}}'
"$ENGINE" pull --quiet "$BASE" >/dev/null
want="$("$ENGINE" image inspect --format "$conf" "$BASE")"
got="$("$ENGINE" image inspect --format "$conf" "$IMAGE")"
if [ "$want" != "$got" ]; then
  echo "the configuration differs from the base's" >&2
  echo "base:  $want" >&2
  echo "image: $got" >&2
  exit 1
fi
echo "$got"

echo "== the commands"
run bash -euo pipefail -c '
  # sed reads all the output: head could make the command fail with SIGPIPE under pipefail.
  check() { printf "%-12s " "$1"; "$@" 2>&1 | sed -n 1p; }
  check gcc --version
  check g++ --version
  check make --version
  check pkg-config --version
  check gh --version
  check shellcheck --version
  check yq --version
  check xz --version
  check zstd --version
  check zip -v
  check unzip -v
  check rsync --version
  check file --version
  check tree --version
  check sqlite3 --version
  check ssh -V
  check gpg --version
  check wget --version
  check python3 --version
  check pip --version
  check git --version
  check git-lfs --version
  check curl --version
  check jq --version
  [ "$(shellcheck --version | sed -n "s/^version: //p")" = 0.12.0 ]
  yq --version | grep -q "mikefarah/yq"

  cd "$(mktemp -d)"
  # cgo, as go test -race needs it
  printf "#include <stdio.h>\nint main(void) { puts(\"cc ok\"); return 0; }\n" > hello.c
  gcc -o hello hello.c && ./hello
  python3 -m venv venv && venv/bin/python -c "print(\"venv ok\")" && venv/bin/pip --version
  printf "a: 1\n" | yq ".a" | grep -qx 1
  printf "zstd ok\n" | zstd -q | zstd -dq
  printf "xz ok\n" | xz | xz -d
'

echo "== the user and sudo"
run sh -euc '
  [ "$(id -un)" = runner ] && [ "$(id -u)" = 1001 ] || { id; echo "not runner (1001)" >&2; exit 1; }
  echo "user: $(id)"
  [ -x /home/runner/run.sh ] || { echo "no /home/runner/run.sh" >&2; exit 1; }
  echo "/home/runner/run.sh is there"
  [ "$(pwd)" = /home/runner ] || { echo "working directory $(pwd)" >&2; exit 1; }
  if sudo -n true 2>/dev/null; then echo "sudo works" >&2; exit 1; fi
  echo "no sudo"
  if touch /usr/local/bin/pumi-test 2>/dev/null; then echo "/usr/local/bin is writable" >&2; exit 1; fi
  echo "system directories are read-only to runner"
'

# Without pumi's options too: the image itself must not give root, whatever runs it.
echo "== no sudo without no-new-privileges"
# shellcheck disable=SC2016 # expanded in the container
"$ENGINE" run --rm --user runner "$IMAGE" sh -euc '
  if command -v sudo >/dev/null; then echo "sudo is in the image: $(command -v sudo)" >&2; exit 1; fi
  if [ -e /etc/sudoers ] || [ -e /etc/sudoers.d ]; then echo "/etc/sudoers is left" >&2; exit 1; fi
  if id -nG | tr " " "\n" | grep -qx sudo; then echo "runner is in the sudo group" >&2; exit 1; fi
  if su -c true root </dev/null 2>/dev/null; then echo "su to root works" >&2; exit 1; fi
  echo "no sudo, no su: $(id)"
'

echo "OK: $IMAGE"
