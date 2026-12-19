# pumi

pumi herds ephemeral GitHub Actions runners on a self-hosted machine.

It runs [runner scale sets](https://docs.github.com/en/actions/hosting-your-own-runners/managing-self-hosted-runners-with-actions-runner-controller/about-actions-runner-controller)
with the [actions/scaleset](https://github.com/actions/scaleset) client. Its runners are podman containers inside one Incus VM,
each used for one job and then removed. One process serves several repositories (one scale set each), with a cap of its own per
repository and one cap for all of them.

```
GitHub  <── HTTPS (outbound only) ──  pumi (host, systemd)
                                        │ incus exec (vsock)
                                        ▼
                                   Runner VM (Incus)
                                     podman: one container per runner, --userns=auto, no capabilities
```

## Isolation

- A job runs in a container of its own, started for it and removed after it (JIT runner, `--rm`).
- Containers are unprivileged: a user namespace of their own (`--userns=auto`), no capabilities, `no-new-privileges` (no sudo),
  seccomp and AppArmor, pid, memory and CPU limits.
- The containers live in a VM, not on the host. The host reaches the VM only through `incus exec` (vsock); the VM has no
  network path to the host other than DHCP and DNS on incusbr0.
- Network: the host's firewall lets the VM out to public addresses only; the VM's own firewall (`deploy/vm/provision.sh`) keeps
  containers away from the VM itself and from every non-public address.
- The GitHub App key is on the host only, sealed with the TPM2 (`systemd-creds`), and given to pumi alone by systemd.
- pumi listens on nothing.

Not covered: containers on the same bridge can reach each other while they run. Run only jobs you would run on a hosted
runner, and keep jobs that use secrets or OIDC on hosted runners. For public repositories, require approval for workflows from
all outside contributors: a pull request from a fork can change the workflow, `runs-on` included.

## Configuration

See [`deploy/config.example.json`](deploy/config.example.json). A workflow uses a scale set by its name:

```yaml
jobs:
  test:
    runs-on: tuna-test
```

| field | meaning |
|---|---|
| `github_app` | The App (Administration: read and write, Metadata: read), installed on the target repositories. The key is the systemd credential `private_key_credential` (or a file, `private_key_file`, for testing). |
| `incus.instance` | The Runner VM. |
| `runner` | The image (pulled again every `image_refresh_hours`: the runner does not update itself), and the limits of each container. `extra_podman_args` adds options to `podman run`. |
| `max_runners` | The cap for all targets together: idle and busy containers. |
| `targets[]` | One scale set each: `repository`, `scale_set` (the name for `runs-on`), `labels` (more labels), `min_idle` (runners that wait for jobs), `max_runners`. |

A target is the pair of `repository` and `scale_set`. Targets of different repositories may use the same `scale_set`, so
workflows of several repositories can all say `runs-on: tuna-gate`; within one repository (compared without regard to case),
each `scale_set` must be different. pumi tells targets apart by an ID, the first 8 hex digits of
`sha256(lower(repository) + "/" + scale_set)`: runners and containers are named `pumi-<scale_set>-<ID>-<random>`, and the
containers carry the labels `pumi.target=<ID>`, `pumi.scale_set` and `pumi.repository`.

## Setup

1. The Runner VM, prepared with [`deploy/vm/provision.sh`](deploy/vm/provision.sh) (it can be run again):
   ```
   sudo incus init images:ubuntu/26.04/cloud pumi-runner --vm -c limits.cpu=4 -c limits.memory=10GiB \
     -c security.secureboot=true -c boot.autostart=true -d root,size=40GiB
   sudo incus start pumi-runner
   sudo incus exec pumi-runner -- cloud-init status --wait
   sudo incus exec pumi-runner -- sh < deploy/vm/provision.sh
   ```
   Containers may reach DNS only at the VM's default gateway (incusbr0). To use another address, pass
   `--env HOST_DNS=<address>` to `incus exec`.
2. A user for pumi: `useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin --groups incus-admin pumi`
3. The App key, sealed with the TPM2, then delete the PEM:
   `systemd-creds encrypt --with-key=tpm2 --name=github-app-key key.pem /etc/credstore.encrypted/pumi-github-app-key`
4. `/etc/pumi/config.json`, the binary in `/usr/local/bin/pumi`, and [`deploy/pumi.service`](deploy/pumi.service).
   `pumi -config /etc/pumi/config.json -check` validates the configuration.
5. `systemctl enable --now pumi`; `journalctl -u pumi -f` shows the runners and the jobs.

On start, pumi removes what an earlier run left behind (containers, and registrations of runners recorded in its state
directory), whatever naming an earlier version used. If it cannot remove the containers, it exits and systemd starts it
again. A restart of pumi therefore cuts off the jobs that were running. While it runs, pumi retries every 10
minutes to remove the registrations it failed to remove (records older than 5 minutes of runners it no longer tracks).

## Measuring

pumi logs JSON lines to the journal (`journalctl -u pumi -o cat`). These tell how busy it is and where jobs wait:

- `runner started`: `startup_ms` is the time to start a runner, from asking GitHub for its JIT config (`jit_ms`) to the end
  of `podman run` (`podman_run_ms`).
- `stats`, every minute for each target: `idle` and `busy` runners, `assigned` (the jobs GitHub has assigned to the scale
  set), `want` (`min_idle` + `assigned`, within the target's `max_runners`), and `over_target_max` (what the target's
  `max_runners` cut off). `cap_denied` counts the times in that minute the shared `max_runners` made the target wait for a
  slot (about one for each runner that had to wait), and `cap_wait_ms` is how long in that minute it waited.
- `stats total`, every minute: the sums of all targets, and `shared_used` and `shared_max` of the shared cap.

`job started` is not when the job started: GitHub may send it together with `job completed`. Take the start from the API:
[`scripts/job-times.sh`](scripts/job-times.sh) shows, per `runs-on` label, how long jobs waited for a runner (`created_at`
to `started_at`) and how long they ran (median, p90, max). Give it hosted labels too to compare:

```sh
scripts/job-times.sh -R yagihash/rivus -l tuna-gate -l ubuntu-latest -s 2026-12-01 -u 2026-12-14
```

A wait much longer than `startup_ms` with `cap_wait_ms` near zero is spent on GitHub's side; a long `cap_wait_ms` or a
non-zero `over_target_max` says a cap is too low.

## Deleting a scale set

pumi does not delete scale sets when it stops (jobs that come during a restart wait for it), so a target removed from the
configuration leaves its scale set on GitHub. `pumi delete-scale-set` deletes one. It reads the App and the key as the service
does, so run it once under systemd with the credential:

```sh
sudo systemd-run --pipe --wait --collect -p User=pumi -p Group=pumi \
  -p LoadCredentialEncrypted=github-app-key:/etc/credstore.encrypted/pumi-github-app-key \
  /usr/local/bin/pumi delete-scale-set -config /etc/pumi/config.json -repository yagihash/rivus -scale-set tuna-test
```

- The repository need not be a target. A scale set that is a target is refused: remove the target and restart pumi first.
- A scale set that a listener holds (a message session) is refused.
- A scale set with registered runners, or whose number of runners cannot be read, is refused without `-force`.

## Build

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o pumi ./cmd/pumi
```

Releases are made by tagpr; `.github/workflows/release.yml` builds, attests and publishes the binaries (immutable releases).
