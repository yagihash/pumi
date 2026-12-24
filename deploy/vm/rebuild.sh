#!/bin/bash
# Rebuilds the Runner VM: builds a new VM beside the old one, and swaps them only after the new one is ready.
#
# Run as root on the host (deploy/pumi-vm-rebuild.service runs it every week). Settings, from the environment
# (the service reads /etc/pumi/vm-rebuild.env):
#
#   INSTANCE   the Runner VM, as in incus.instance of pumi's configuration (pumi-runner)
#   VM_IMAGE   the image of the new VM (images:ubuntu/26.04/cloud)
#   VM_CPU     limits.cpu (4)
#   VM_MEMORY  limits.memory (10GiB)
#   VM_DISK    the size of the root disk (40GiB)
#   HOST_DNS   the DNS that containers may reach; given to provision.sh (empty: the VM's default gateway)
#   IMAGE      the runner image that provision.sh pulls, as in runner.image (ghcr.io/actions/actions-runner:latest)
#   PROVISION  provision.sh (the one next to this script)
#   SERVICE    pumi's systemd unit (pumi.service)
#
# 1. Build <INSTANCE>-next and provision it. If this fails, <INSTANCE>-next is deleted; the old VM and pumi are not touched.
# 2. Stop <INSTANCE>-next and pumi (it waits for the running jobs up to its drain_timeout_seconds), stop the old VM and rename it to <INSTANCE>-old,
#    rename <INSTANCE>-next to <INSTANCE>, start it and check it again. If this fails, the old VM gets its name back and
#    is started again, and so is pumi.
# 3. Start pumi and delete <INSTANCE>-old.
set -euo pipefail

INSTANCE="${INSTANCE:-pumi-runner}"
VM_IMAGE="${VM_IMAGE:-images:ubuntu/26.04/cloud}"
VM_CPU="${VM_CPU:-4}"
VM_MEMORY="${VM_MEMORY:-10GiB}"
VM_DISK="${VM_DISK:-40GiB}"
HOST_DNS="${HOST_DNS:-}"
IMAGE="${IMAGE:-ghcr.io/actions/actions-runner:latest}"
PROVISION="${PROVISION:-$(dirname "$(readlink -f "$0")")/provision.sh}"
SERVICE="${SERVICE:-pumi.service}"

NEXT="${INSTANCE}-next"
OLD="${INSTANCE}-old"

log() { echo "rebuild.sh: $*" >&2; }
die() {
  log "$*"
  exit 1
}

exists() { incus info "$1" >/dev/null 2>&1; }

running() { [ "$(incus list "^$1\$" --format csv --columns s)" = "RUNNING" ]; }

# stop shuts the VM down, and forces it off if that takes more than 2 minutes.
stop() { incus stop --timeout 120 "$1" || incus stop --force "$1"; }

# wait_agent waits until incus exec works in the VM (its agent is up).
wait_agent() {
  for _ in $(seq 1 90); do
    if incus exec "$1" -- true >/dev/null 2>&1; then
      return 0
    fi
    sleep 2
  done
  log "the agent of $1 did not come up"
  return 1
}

# check fails unless the VM is ready for runners.
check() {
  incus exec "$1" -- podman info --format 'network={{.Host.NetworkBackend}} runtime={{.Host.OCIRuntime.Name}} seccomp={{.Host.Security.SECCOMPEnabled}} apparmor={{.Host.Security.AppArmorEnabled}}'
  incus exec "$1" -- nft list table inet pumi_vm >/dev/null
  incus exec "$1" -- nft list table bridge pumi_vm_bridge >/dev/null
  incus exec "$1" -- podman image exists "$IMAGE"
  log "$1 is ready"
}

# Where the script is, for on_exit to undo.
phase=preflight
pumi_wanted=no

on_exit() {
  local rc=$?
  set +e
  trap - EXIT INT TERM
  if [ "$rc" -eq 0 ]; then
    exit 0
  fi
  case "$phase" in
    build)
      log "building $NEXT failed; deleting it. $INSTANCE and pumi are as they were"
      incus delete --force "$NEXT"
      ;;
    switch)
      # Work out where things are from the VMs themselves: a signal is handled only after the command it came in ends.
      log "switching to the new VM failed; going back to the old one"
      if exists "$OLD"; then
        if exists "$INSTANCE"; then
          incus stop --force "$INSTANCE"
          incus rename "$INSTANCE" "$NEXT" || incus delete --force "$INSTANCE"
        fi
        incus rename "$OLD" "$INSTANCE"
      fi
      if exists "$NEXT"; then
        incus delete --force "$NEXT"
      fi
      if exists "$INSTANCE" && ! running "$INSTANCE"; then
        incus start "$INSTANCE"
      fi
      if [ "$pumi_wanted" = yes ]; then
        systemctl start "$SERVICE"
      fi
      ;;
    cleanup)
      log "$INSTANCE has been rebuilt and pumi started, but $OLD could not be deleted: delete it by hand (incus delete --force $OLD)"
      ;;
  esac
  exit "$rc"
}
trap on_exit EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

[ "$(id -u)" -eq 0 ] || die "run as root"
command -v incus >/dev/null || die "incus is not found"
[ -r "$PROVISION" ] || die "cannot read $PROVISION; set PROVISION"
exec 9>/run/lock/pumi-vm-rebuild.lock
flock --nonblock 9 || die "another rebuild is running"
exists "$INSTANCE" || die "$INSTANCE does not exist; create it as in README.md first"
# The VMs are behind the host's firewall (deploy/host/firewall.sh). The rebuild goes on without it; this is where a
# host that lost it, or never had it, says so every week.
if command -v nft >/dev/null && ! nft list table inet pumi_host >/dev/null 2>&1; then
  log "warning: the host's firewall for the VM (the table inet pumi_host of deploy/host/firewall.sh) is not loaded"
fi
exists "$OLD" && die "$OLD exists, left by an earlier rebuild: see which VM works, and delete or rename the other"
if exists "$NEXT"; then
  log "deleting $NEXT, left by an earlier rebuild"
  incus delete --force "$NEXT"
fi

phase=build
log "building $NEXT from $VM_IMAGE (cpu=$VM_CPU memory=$VM_MEMORY disk=$VM_DISK)"
incus init "$VM_IMAGE" "$NEXT" --vm -c limits.cpu="$VM_CPU" -c limits.memory="$VM_MEMORY" \
  -c security.secureboot=true -c boot.autostart=false -d root,size="$VM_DISK"
incus start "$NEXT"
wait_agent "$NEXT"
# 2 means that cloud-init finished with recoverable errors.
cloud_init=0
timeout 15m incus exec "$NEXT" -- cloud-init status --wait >/dev/null || cloud_init=$?
case "$cloud_init" in
  0) ;;
  2) log "cloud-init in $NEXT finished with recoverable errors" ;;
  *) die "cloud-init in $NEXT failed ($cloud_init)" ;;
esac
provision_env=(--env "IMAGE=$IMAGE")
if [ -n "$HOST_DNS" ]; then
  provision_env+=(--env "HOST_DNS=$HOST_DNS")
fi
timeout 30m incus exec "$NEXT" "${provision_env[@]}" -- sh <"$PROVISION"
check "$NEXT"
stop "$NEXT"
incus config set "$NEXT" boot.autostart=true

# pumi is started again if it is running or enabled: is-active is false while systemd waits to restart it.
if systemctl is-active --quiet "$SERVICE" || systemctl is-enabled --quiet "$SERVICE"; then
  pumi_wanted=yes
fi
phase=switch
log "stopping $SERVICE (it is started again afterwards: $pumi_wanted)"
systemctl stop "$SERVICE"
if running "$INSTANCE"; then
  stop "$INSTANCE"
fi
incus rename "$INSTANCE" "$OLD"
incus rename "$NEXT" "$INSTANCE"
incus start "$INSTANCE"
wait_agent "$INSTANCE"
check "$INSTANCE"
if [ "$pumi_wanted" = yes ]; then
  log "starting $SERVICE"
  systemctl start "$SERVICE"
fi

phase=cleanup
incus delete --force "$OLD"
log "done: $INSTANCE has been rebuilt"
