# pumi

pumi herds ephemeral GitHub Actions runners on a self-hosted machine.

It runs [runner scale sets](https://docs.github.com/en/actions/hosting-your-own-runners/managing-self-hosted-runners-with-actions-runner-controller/about-actions-runner-controller)
with the [actions/scaleset](https://github.com/actions/scaleset) client. Its runners are podman containers inside one Incus VM,
each used for one job and then removed. One process serves several repositories (one scale set each), with a cap of its own per
repository and one cap for all of them. It can serve every repository the GitHub App is installed on, without a change of
its configuration (`auto_targets`).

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
  seccomp and AppArmor, and a limit on the number of processes (`runner.pids_limit`). Memory and CPU are limited only
  when `runner.memory` and `runner.cpus` are set, as in [`deploy/config.example.json`](deploy/config.example.json).
- The containers live in a VM, not on the host. The host reaches the VM only through `incus exec` (vsock); the VM has no
  network path to the host other than DHCP and DNS on incusbr0.
- Network: the host's firewall ([`deploy/host/firewall.sh`](deploy/host/firewall.sh)) lets the VM reach DHCP and DNS at
  the bridge's address and public IPv4 addresses, and nothing else: no other service of the host, no private address of
  the network the host is in, and no IPv6 beyond the host. [`deploy/host/check-firewall.sh`](deploy/host/check-firewall.sh)
  checks this from the VM, and CI tests the rules in network namespaces. The VM's own firewall
  (`deploy/vm/provision.sh`) keeps containers away from the VM itself, from every non-public address, and from each
  other (a `bridge` table drops frames between two ports of podman's bridge).
  [`deploy/vm/check-isolation.sh`](deploy/vm/check-isolation.sh) checks this in the VM, and CI runs it on a hosted
  runner.
- AppArmor: `provision.sh` makes podman start containers with a profile of pumi's own, `pumi-runner`: podman's default
  profile with signal and ptrace rules for stacked labels added, and nothing else loosened. On Ubuntu 26.04 a container's
  label is stacked with crun's (`crun//&pumi-runner`), and podman's default profile then denies every signal inside the
  container, which makes the .NET runner crash now and then. Why, and when it could go:
  [AppArmor profile of the runners](docs/operations.md#apparmor-profile-of-the-runners).
- The GitHub App key is on the host only, sealed with the TPM2 (`systemd-creds`), and given to pumi alone by systemd.
- With `runner.verify`, runners start only from an image whose build provenance pumi verified, by its digest (see
  [Verifying the runner image](#verifying-the-runner-image)). A tag of a registry can be moved to other contents; a
  digest cannot.
- pumi listens on nothing.

Not covered:

- Containers share the kernel of the Runner VM. A job that breaks out of its container reaches the VM: the jobs that run
  at the same time, the image store, and every later job until the VM is rebuilt (see
  [Rebuilding the Runner VM](#rebuilding-the-runner-vm)). The host stays behind the VM.
- A job reaches the Internet freely, as on a hosted runner.
- pumi itself is not kept from the host. It is in the group `incus-admin` so that it can run `incus exec`, and that
  group may do anything with Incus, which amounts to root on the host (an instance with the host's disk, for one). The
  sandbox of [`pumi.service`](deploy/pumi.service) (no capabilities, a read-only system) therefore holds only as long
  as nobody runs code as pumi. What limits that: pumi listens on nothing; from the VM it reads only the bounded output
  of podman, and passes nothing of it to a command on the host unchecked (names of containers go back into the VM
  only, digests must look like digests). Incus's restricted group (`incus`, with a project of its own for the VM)
  would take the rights away; pumi is not set up that way here.
- The tokens that register the runners are those of the whole installation: Administration: read and write on every
  repository the App is installed on. The scale set client asks GitHub for its token without narrowing it; only the
  tokens pumi itself asks for (to list the repositories and read their settings) are limited to reading. Whoever takes
  over pumi or the host has those rights, so install the App only on the repositories pumi serves.

Run only jobs you would run on a hosted runner, and keep jobs that use secrets or OIDC on hosted runners. For public
repositories, require approval for workflows from all outside contributors: a pull request from a fork can change the
workflow, `runs-on` included.

## Configuration

See [`deploy/config.example.json`](deploy/config.example.json). A workflow uses a scale set by its name:

```yaml
jobs:
  test:
    runs-on: tuna-test
```

| field | meaning |
|---|---|
| `github_app` | The App (Administration: read and write, Metadata: read), installed on the target repositories and on no others (see [Isolation](#isolation)). The key is the systemd credential `private_key_credential` (or a file, `private_key_file`, for testing). |
| `incus.instance` | The Runner VM. |
| `runner` | The image (pulled again every `image_refresh_hours`, 24 when it is 0 or left out: the runner does not update itself, and the pull cannot be turned off), and the limits of each container (`pids_limit`, default 4096; `memory` and `cpus`, which have no default: without them a container has no memory or CPU limit). `extra_podman_args` adds options to `podman run`. `exit_timeout_seconds` (default 60) is how long pumi waits, after a job completed, for its runner to exit by itself (it uploads the rest of the job's logs) before it stops the container by force. |
| `runner.verify` | Optional. pumi verifies the build provenance of each image it pulls, and starts runners only from a digest it verified (see [Verifying the runner image](#verifying-the-runner-image)): `repository` (owner/name that built the image), `signer_workflow` (owner/name/.github/workflows/<file>), `source_ref` (optional, such as `refs/heads/main`), `command` (gh, default `gh` in `$PATH`). Without it, runners start from `image` by its tag, unverified, as for the official image, which has no attestation. |
| `max_runners` | The cap for all targets together: idle and busy containers. |
| `drain_timeout_seconds` | How long pumi, when it stops, waits for the running jobs to finish (default 120; see [Stopping](#stopping)). |
| `targets[]` | One scale set each: `repository`, `scale_set` (the name for `runs-on`), `labels` (more labels), `min_idle` (runners that wait for jobs), `max_runners`. |
| `auto_targets` | A target for every repository the App is installed on (see below): `enabled`, `scale_set` (default `pumi-small`), `labels`, `min_idle` (default 0), `max_runners`, `exclude` (owner/name), `refresh_minutes` (default 10). |

A target is the pair of `repository` and `scale_set`. Targets of different repositories may use the same `scale_set`, so
workflows of several repositories can all say `runs-on: tuna-gate`; within one repository (compared without regard to case),
each `scale_set` must be different. pumi tells targets apart by an ID, the first 8 hex digits of
`sha256(lower(repository) + "/" + scale_set)`: runners and containers are named `<scale_set>-<ID>-<random>`, and the
containers carry the labels `pumi.target=<ID>`, `pumi.scale_set` and `pumi.repository`.

pumi serves the `targets` whatever their repositories are. For the **public** ones it reads the approval policy for
workflows from pull requests of forks, on start and every hour, and logs a warning (`a target is in a public repository
that does not require approval for workflows from all outside contributors ...`) unless it is
`all_external_contributors`: a pull request from a fork can change the workflow, `runs-on` included, so without that
approval its code runs on pumi's runners. `auto_targets` do not serve such a repository at all (see below).

### Auto targets

With `auto_targets.enabled`, pumi lists the repositories the App is installed on (`GET /installation/repositories`) on
start and every `refresh_minutes`, and serves the scale set `auto_targets.scale_set` in each of them with the settings of
`auto_targets`, without a restart:

- A repository added to the installation gets the scale set and a listener at the next refresh.
- A repository that is no longer a target (removed from the installation, archived, or a public repository whose approval
  policy was loosened) loses its listener and its runners (a running job is cut off), and pumi deletes its scale set if
  the App can still reach it; if it cannot, pumi logs it and the scale set is left on GitHub.
- Forks, archived and disabled repositories, and those in `exclude`, are not targets. On start, pumi deletes the
  `auto_targets.scale_set` of the repositories in `exclude` if they have one.
- A repository with a target of the same `scale_set` in `targets` is served with the settings of `targets` instead.
- A **public** repository is a target only while its approval policy for workflows from pull requests of forks is
  `all_external_contributors` (Settings → Actions → General → "Require approval for all external contributors"); pumi
  reads it (`GET /repos/{owner}/{repo}/actions/permissions/fork-pr-contributor-approval`, Administration: read) at every
  refresh and logs a warning for the repositories it skips. Private repositories are not checked.
- If the policy cannot be read for now (GitHub's API fails, a rate limit), the repository stays a target for up to an hour
  after pumi last read its policy as the required one (with `refresh_minutes` over 40, for one and a half times
  `refresh_minutes`), so that a failure of the API does not cut off its jobs; after that it is removed like one whose
  policy was loosened. A repository whose policy pumi has not read yet (a new one, a private one that was made public,
  any one right after pumi starts) is not a target until the policy can be read. An answer that trying again does not
  change (403, 404) removes the target at once.
- If the listing fails, the auto targets of the last refresh are kept until the next one. The policies of the public ones
  are still read, and count as above. That a private repository was made public is noticed only once the listing works.

The App needs no permission other than the ones above; pumi asks for a token limited to Administration: read and Metadata:
read for the listing and the policies. `min_idle` of `auto_targets` applies to every auto target; the configuration
checks that one of them fits in `max_runners` next to `targets`, and pumi warns when the min_idle of all targets served add up
to more than `max_runners` (the shared cap still holds; some targets then get fewer idle runners).

## Setup

1. The Runner VM, prepared with [`deploy/vm/provision.sh`](deploy/vm/provision.sh) (it can be run again):
   ```
   sudo incus init images:ubuntu/26.04/cloud pumi-runner --vm -c limits.cpu=4 -c limits.memory=10GiB \
     -c security.secureboot=true -c boot.autostart=true -d root,size=40GiB
   sudo incus start pumi-runner
   sudo incus exec pumi-runner -- cloud-init status --wait
   sudo incus exec pumi-runner -- sh < deploy/vm/provision.sh
   ```
   `sudo incus exec pumi-runner -- sh < deploy/vm/check-isolation.sh` checks the containers' network afterwards.
   Containers may reach DNS only at the VM's default gateway (incusbr0). To use another address, pass
   `--env HOST_DNS=<address>` to `incus exec`.
2. The host's firewall for the VM (it can be run again; see [The host's firewall](#the-hosts-firewall)):
   ```
   sudo sh deploy/host/firewall.sh
   sudo sh deploy/host/check-firewall.sh
   ```
   If the VM is not on incusbr0, give both the bridge (`sudo env BRIDGE=<name> sh ...`); if `provision.sh` got a
   `HOST_DNS`, give `firewall.sh` the same (`sudo env HOST_DNS=<address> sh deploy/host/firewall.sh`). `firewall.sh` keeps
   these settings for its next runs.
3. A user for pumi: `useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin --groups incus-admin pumi`
4. The App key, sealed with the TPM2, then delete the PEM:
   `systemd-creds encrypt --with-key=tpm2 --name=github-app-key key.pem /etc/credstore.encrypted/pumi-github-app-key`
5. `/etc/pumi/config.json`, the binary in `/usr/local/bin/pumi`, and [`deploy/pumi.service`](deploy/pumi.service).
   With `runner.verify`, [gh](https://github.com/cli/cli#installation) (GitHub's own package; Ubuntu's is too old) on the host.
   `pumi -config /etc/pumi/config.json -check` validates the configuration.
6. `systemctl enable --now pumi`; `journalctl -u pumi -f` shows the runners and the jobs.

Updates, renewing the App key, adding and removing targets, rebuilding the Runner VM, falling back to hosted runners, and
the checks are in [`docs/operations.md`](docs/operations.md).

On start, pumi removes what an earlier run left behind (containers, and registrations of runners recorded in its state
directory), whatever naming an earlier version used. If it cannot remove the containers, it exits and systemd starts it
again. While it runs, pumi retries every 10 minutes to remove the registrations it failed to remove (records older than 5
minutes of runners it no longer tracks).

A target that cannot be started (its repository left the App's installation, GitHub refuses it for now) does not stop
the others. pumi logs `start target; trying again` at ERROR, serves the rest, and tries the target again: one of
`targets` after 5 seconds and then twice as long each time, up to every 5 minutes; an auto target at the next refresh.

A scale set that is deleted on GitHub while pumi serves it is made again. When the listener of a target has failed three
times in a row, pumi looks the scale set up; if it is gone (or another one has its name), pumi logs `the scale set is
gone on GitHub` at ERROR, removes the runners of the target, and starts the target anew.

### Stopping

On SIGTERM (`systemctl stop` or `restart`, the shutdown of the host), pumi drains before it stops:

1. It takes no new jobs: the listeners tell GitHub that the scale sets take none, and pumi acquires none. Jobs that come
   meanwhile stay queued on GitHub, and the pumi that starts next takes them.
2. It removes the idle runners (their registrations first; one that just got a job is kept, as a busy one).
3. It waits for the busy runners to finish their jobs and exit, up to `drain_timeout_seconds` (default 120).
4. It removes what is left, as it did before drains: a job still running after `drain_timeout_seconds` is cut off.

SIGINT, or a second SIGTERM while pumi drains (`systemctl kill --kill-whom=main pumi`), makes it skip the rest of the
drain and stop at once.
`TimeoutStopSec=180s` of [`deploy/pumi.service`](deploy/pumi.service) holds the 120 s of the drain and up to 45 s to remove
the runners; raise it when raising `drain_timeout_seconds`, or systemd kills pumi before the drain ends (the next start
removes what it left).

The journal tells how it went: `draining: taking no new jobs and waiting for the running ones to finish` with
`waiting_runners`, a `draining` line each time that number goes down, and at the end `drain finished`, `drain timed out;
stopping the runners left` or `drain interrupted; stopping the runners left now` (with `waited_ms`).

Nothing the Runner VM or GitHub fail to answer holds up the stop. Each command in the VM and each request for a
runner has a time limit of its own (5 minutes for `podman run`, 1 minute for the list of containers and for a JIT
configuration, 30 minutes for a pull), and the drain keeps `drain_timeout_seconds` even while a target is still waiting
for such an answer: its last line then has `held_up` in place of `waiting_runners`.

## Runner image

The official runner image (`ghcr.io/actions/actions-runner`) has little beyond git, curl, jq and unzip, and a job cannot
add to it: it runs as `runner` with no capabilities and `no-new-privileges` (no sudo, no apt).
[`images/runner/Containerfile`](images/runner/Containerfile) adds basic commands of ubuntu-latest to it, and
[`.github/workflows/runner-image.yml`](.github/workflows/runner-image.yml) publishes it as
`ghcr.io/yagihash/pumi-runner`, attested with build provenance. Set `runner.image` to `ghcr.io/yagihash/pumi-runner:latest`
to use it (see [`docs/operations.md`](docs/operations.md#switching-the-runner-image)).

| what | from |
|---|---|
| build-essential (gcc, g++, make, for cgo and `go test -race`), pkg-config | Ubuntu |
| gh | GitHub CLI's apt repository (`cli.github.com/packages`; its keys are checked against their fingerprints). Ubuntu's gh is too old to work. |
| shellcheck | the release binary, version and sha256 pinned (Ubuntu's is older) |
| yq ([mikefarah/yq](https://github.com/mikefarah/yq)) | the release binary, version and sha256 pinned (Ubuntu's `yq` is another tool) |
| git-lfs, xz-utils, zstd, zip, rsync, file, tree, sqlite3, openssh-client, gnupg, wget | Ubuntu |
| python3 with pip and venv | Ubuntu |

There is no sudo: the base's sudo (passwordless for `runner`) is removed, so the image gives no root even without pumi's
`no-new-privileges`. There is no docker, and no toolchains of languages other than Python: use the `setup-*` actions (Go, Node.js
and so on). The base's user (`runner`), working directory, environment and `/home/runner/run.sh` are kept, as pumi runs
`/home/runner/run.sh` as `runner`.

The workflow builds the image on pull requests and checks it with [`images/runner/test.sh`](images/runner/test.sh) (every
command runs, the user is `runner`, there is no sudo with or without pumi's options, the configuration is the base's) without pushing it. On main (a
push that changes `images/runner/` or the workflow, every Monday, or by hand) it pushes the image as
`<runner version>-<date>.<run number>.<run attempt>` (for example `2.339.1-20261220.12.1`), which is never overwritten,
attests the digest, and then moves `latest` to it. `latest` moves only after the attestation is in the registry and
verifies, so it never names an image that a pumi with `runner.verify` would refuse; when the attestation fails, `latest`
stays on the image before. The weekly build brings in the updates of Ubuntu's packages (`apt-get upgrade`) and of gh.

To add a command:

- From Ubuntu: add its package to the `apt-get install` of the Containerfile (with `--no-install-recommends`, as there).
- Not from Ubuntu: download a release pinned by version and sha256, as shellcheck and yq are.
- Add a check of it to `images/runner/test.sh` (at least `--version`).

Renovate updates the base image (its tag and digest in `FROM`), and merges minor and patch updates by itself 7 days after
the release. The runner does not update itself, and GitHub stops giving jobs to runners some weeks after a newer release:
the job `runner-version` of the workflow fails when the pinned runner is behind a release older than 14 days (a Renovate
PR left waiting, a major update), and the weekly run makes this show up as a failed run. shellcheck and yq are updated by hand, with their sha256.

## Verifying the runner image

With `runner.verify`, pumi takes in the runner image this way, on start and every `image_refresh_hours`:

1. `podman pull` `runner.image` in the Runner VM, and read the digest of the registry's manifest it pulled
   (`podman image inspect --format '{{.Digest}}'`; for a multi-platform image, the digest of its index too).
2. On the host, verify the build provenance of that digest with `gh attestation verify oci://<repository>@<digest>
   --bundle-from-oci --repo <repository> --signer-workflow <signer_workflow> --deny-self-hosted-runners
   [--source-ref <source_ref>]`, and check the repository, the workflow, the runner and the ref again in what gh reports.
3. If it passes, tag the image `<repository>:pumi-verified` in the VM (so that it keeps a name, and podman still finds
   it by digest, after `latest` moves on), and start the runners from then on from `<repository>@<digest>`
   (`--pull=never` as before). The log says `runner image verified`, with the digest and the commit it was built from.
4. If it fails, the new image is not used: runners keep starting from the digest verified before, and the log says
   `runner image not verified` at ERROR. If no image has been verified since pumi started, pumi starts no runners (jobs
   wait in the queue), logs `no verified runner image` at ERROR, and tries again after 30 seconds, then twice as long
   each time, up to every 10 minutes.

gh reads the attestation from the registry (`--bundle-from-oci`), where `runner-image.yml` pushes it beside the image,
and Sigstore's trusted roots through their TUF repositories. It wants a GitHub token although it reads nothing with it:
pumi gives it a token of the App's installation with the metadata permission only. gh keeps its configuration and the
TUF cache in `<state_dir>/gh`, as the unit's sandbox hides the home directory.

pumi calls gh rather than verifying in itself with [sigstore-go](https://github.com/sigstore/sigstore-go): gh is what
checks the releases of pumi on the host already (with the same flags), and GitHub keeps its rules for its attestations
up to date; sigstore-go would add some 60 modules to pumi, and go-licenses, as the release runs it, finds no license for
some of their packages (in-toto's, cyberphone's json-canonicalization) and fails.

## Measuring

pumi logs JSON lines to the journal (`journalctl -u pumi -o cat`). These tell how busy it is and where jobs wait:

- `runner started`: `startup_ms` is the time to start a runner, from asking GitHub for its JIT config (`jit_ms`) to the end
  of `podman run` (`podman_run_ms`).
- `runner removed` after `job completed`: `retire_ms` is the time from the completed job to the removal of its runner, and
  `exit` tells how it ended: `exited` (the runner exited by itself within `exit_timeout_seconds`), `forced` (it did not, and
  pumi stopped the container; a WARN says so), or `stopped` (pumi was stopping). Until then the runner holds its slot of
  the shared `max_runners`, but not of its target's `max_runners`: the next job of the target does not wait for it.
  `mem_peak_mib` is the most memory the runner's container used at one time, and `cpu_s` the CPU time it used, in seconds,
  both read when the job completed. They are missing if pumi could not read them, as when the runner had exited already.
- `stats`, every minute for each target: `busy` runners (running a job) and `idle` ones (waiting for a job), `exiting`
  (runners of completed jobs that pumi waits for to exit), `assigned` (the jobs GitHub has assigned to the scale set),
  `want` (`min_idle` + `assigned`, within the target's `max_runners`), and `over_target_max` (what the target's
  `max_runners` cut off). `cap_denied` counts the times in that minute the shared `max_runners` made the target wait for a
  slot (about one for each runner that had to wait), and `cap_wait_ms` is how long in that minute it waited.
- `stats total`, every minute: the sums of all targets, and `shared_used` and `shared_max` of the shared cap.

`busy` does not wait for `job started`: before it writes the stats, pumi looks once in the Runner VM for the containers in
which the runner has a `Runner.Worker` process, which it has only while it runs a job. If that fails, a WARN says so, and a
runner whose `job started` has not come yet counts as `idle` in those stats (unless it was seen busy before).

`job started` is not when the job started: GitHub may send it together with `job completed`. Take the start from the API:
[`scripts/job-times.sh`](scripts/job-times.sh) shows, per `runs-on` label, how long jobs waited for a runner (`created_at`
to `started_at`) and how long they ran (median, p90, max). Give it hosted labels too to compare:

```sh
scripts/job-times.sh -R yagihash/rivus -l tuna-gate -l ubuntu-latest -s 2026-12-01 -u 2026-12-14
```

A wait much longer than `startup_ms` with `cap_wait_ms` near zero is spent on GitHub's side; a long `cap_wait_ms` or a
non-zero `over_target_max` says a cap is too low.

To choose `runner.memory` and the shared `max_runners`, take the largest `mem_peak_mib` and `cpu_s` of each repository:

```sh
journalctl -u pumi -o cat --since -7d | jq -Rn '[inputs | fromjson? | select(.msg == "runner removed" and .mem_peak_mib)] | group_by(.repository)[] | {repository: .[0].repository, jobs: length, mem_peak_mib_max: (map(.mem_peak_mib) | max), cpu_s_max: (map(.cpu_s) | max)}'
```

`mem_peak_mib` counts the page cache of the files the job read and wrote too, which the kernel gives up when memory gets
short: a peak near `runner.memory` does not by itself say that the job needs that much.

## The host's firewall

A job that breaks out of its container is root in the Runner VM, and can then change the VM's own firewall. What keeps
it from the host and from the network the host is in is the host: [`deploy/host/firewall.sh`](deploy/host/firewall.sh)
loads a table, `inet pumi_host`, for everything that comes in at the bridge of Incus.

- For the host itself: DHCP, and DNS at the bridge's own address. Nothing else, at none of the host's addresses.
- To forward: public IPv4 addresses only. IPv6 is not forwarded: the IPv6 addresses of the machines next to the host are
  global ones, which no list of prefixes tells from the Internet's. It is refused, not dropped, so programs in the VM go
  on with IPv4 at once.
- Packets with a source address that is not one of the bridge's network are dropped, so the VM cannot pass for another
  machine.

The table stands next to what the host has already (the table of Incus, ufw, docker): a packet that any table drops is
dropped, so it opens nothing that is closed elsewhere and nothing elsewhere opens what it closes. The rules name the
bridge, not the VM, so they hold for the VM that a [rebuild](#rebuilding-the-runner-vm) builds beside the old one too.
`firewall.sh` writes `/etc/pumi/host-firewall.nft` and `pumi-firewall.service`, which loads it before the network comes
up at boot; `pumi.service` starts it with pumi if it is installed. A drop-in makes `nftables.service` load it again
whenever that service starts, reloads or stops, should its file flush the whole ruleset. That leaves a moment without
the table; `include "/etc/pumi/host-firewall.nft"` as the last line of `/etc/nftables.conf` closes it (not needed if that
file does not flush). `nft flush ruleset` by hand takes the table away until `systemctl restart pumi-firewall`.

[`deploy/host/check-firewall.sh`](deploy/host/check-firewall.sh) probes from the VM what it can reach: for the time of
the check it starts listeners on the host and a network namespace with a non-public address next to it. It tells what
the VM can reach, whichever rules see to it, so it can be run before `firewall.sh` too. It is a sample: it does not try
every address, nor forged ones.
[`deploy/host/test.sh`](deploy/host/test.sh) tests the rules and the check without a host, in network namespaces; CI
runs it.

Not covered:

- Other instances on the same bridge: frames between two ports of a bridge do not pass these rules (with `br_netfilter`
  loaded, as docker does, they do, and are dropped). Give the Runner VM a bridge of its own if the host runs others.
- Public addresses that belong to the network the host is in, such as the public address of its router.
- Names: the VM can ask the bridge's DNS server for whatever the host's DNS servers know.

To take the firewall away again:

```sh
sudo rm /etc/systemd/system/nftables.service.d/pumi-firewall.conf
sudo systemctl disable --now pumi-firewall.service
sudo rm /etc/systemd/system/pumi-firewall.service /etc/pumi/host-firewall.nft && sudo systemctl daemon-reload
```

## Rebuilding the Runner VM

Containers are removed after each job, but the VM (its image store, logs and packages) stays. So that a VM spoiled by an
escape from a container does not stay long, [`deploy/vm/rebuild.sh`](deploy/vm/rebuild.sh) builds a new one, and
[`deploy/pumi-vm-rebuild.timer`](deploy/pumi-vm-rebuild.timer) runs it early on Sundays (01:30 to 01:45), away from
unattended-upgrades (03:30, and a reboot at 04:00).

1. It builds `pumi-runner-next` beside the Runner VM and prepares it with `provision.sh`, while pumi goes on. If this fails,
   it deletes `pumi-runner-next` and leaves the Runner VM and pumi as they are. It logs a warning when
   [the host's firewall](#the-hosts-firewall) is not loaded, and goes on.
2. It stops pumi (which waits for the running jobs; see [Stopping](#stopping)), stops the Runner VM and renames it to `pumi-runner-old`, renames
   `pumi-runner-next` to `pumi-runner`, starts it and checks it again. If this fails, the old VM gets its name back and is
   started again, and so is pumi.
3. It starts pumi (if it was running or is enabled) and deletes `pumi-runner-old`.

Pumi's configuration is not changed: the VM keeps its name. If `pumi-runner-old` is left (the rebuild was killed while it
switched VMs), later rebuilds refuse to run until it is deleted or renamed by hand.

To install:

```sh
sudo install -D -m 0755 deploy/vm/rebuild.sh /usr/local/lib/pumi/rebuild.sh
sudo install -D -m 0644 deploy/vm/provision.sh /usr/local/lib/pumi/provision.sh
sudo install -m 0644 deploy/pumi-vm-rebuild.service deploy/pumi-vm-rebuild.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now pumi-vm-rebuild.timer
```

The VM is made as in Setup. To change it, write `/etc/pumi/vm-rebuild.env` (the names are listed at the top of
`rebuild.sh`), for example:

```sh
VM_CPU=8
VM_MEMORY=16GiB
VM_DISK=80GiB
HOST_DNS=10.0.0.1
```

`INSTANCE` must be `incus.instance` of pumi's configuration, and `IMAGE` should be its `runner.image`. To rebuild once by
hand: `sudo systemctl start pumi-vm-rebuild.service` (it returns when done; `journalctl -u pumi-vm-rebuild` shows how it
went). `systemctl list-timers pumi-vm-rebuild.timer` shows the next run.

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
