# Operations

How to run pumi on its host day to day. The setup itself is in the [README](../README.md#setup). The commands assume the
layout of the README and of [`deploy/`](../deploy):

| what | where |
|---|---|
| binary | `/usr/local/bin/pumi` |
| unit | `/etc/systemd/system/pumi.service` (the same as [`deploy/pumi.service`](../deploy/pumi.service)) |
| configuration | `/etc/pumi/config.json` |
| state | `/var/lib/pumi` (runner records in `/var/lib/pumi/runners/`) |
| App key | `/etc/credstore.encrypted/pumi-github-app-key`, the credential `github-app-key`, sealed with the TPM2 (PCR 7) |
| Runner VM | the Incus VM `pumi-runner` (`incus.instance`) |
| VM rebuild | `/usr/local/lib/pumi/rebuild.sh`, `pumi-vm-rebuild.service` and `pumi-vm-rebuild.timer` |

Commands with `sudo` run on the host; the others run on any machine with `gh` logged in.

Restarting or stopping pumi waits for the jobs that are running, up to `drain_timeout_seconds` (default 120 s; see
[Stopping](../README.md#stopping)): pumi takes no new jobs meanwhile (they stay queued for the next start), and cuts off
the jobs still running after that. `systemctl restart pumi` returns when the drain ends. To stop at once, run
`sudo systemctl kill --kill-whom=main pumi` while it drains. Before a restart, see whether runners are busy:

```sh
journalctl -u pumi -o cat --since -2min | grep '"msg":"stats total"' | tail -1
```

`busy` is the number of runners with a job.

On start, pumi first waits until `incus exec` reaches the Runner VM and GitHub gives the App an installation token, as
right after the host boots, while the VM and its agent are starting or the name lookups do not work yet. It logs
`"msg":"waiting"` at INFO with what it waits for, and `"msg":"ready"` once it is. It does not start a stopped VM. A
failure that waiting does not cure, such as GitHub refusing the App (401), stops it at once; after 5 minutes it stops
with an error, and systemd starts it again. The pull of the runner image that follows is tried again the same way, as
the network inside the VM may come up after its agent.

- [Updating pumi](#updating-pumi)
- [Renewing the App key](#renewing-the-app-key)
- [Adding and removing targets](#adding-and-removing-targets)
- [Rebuilding the Runner VM](#rebuilding-the-runner-vm)
- [Runner logs in the VM](#runner-logs-in-the-vm)
- [Switching the runner image](#switching-the-runner-image)
- [Falling back to hosted runners](#falling-back-to-hosted-runners)
- [Checks at a glance](#checks-at-a-glance)

## Updating pumi

Releases are immutable, and `.github/workflows/release.yml` attests the archives and the checksums with build provenance.
Check both before the binary goes on the host.

1. Download the archive and check it (on any machine):

   ```sh
   VER=0.2.0   # the version to install, without v
   cd "$(mktemp -d)"
   gh release download "v$VER" -R yagihash/pumi -p "pumi_${VER}_linux_amd64.tar.gz" -p "pumi_${VER}_checksums.txt"
   # The Release itself is attested and has not been changed.
   gh release verify "v$VER" -R yagihash/pumi
   gh release verify-asset "v$VER" "pumi_${VER}_linux_amd64.tar.gz" -R yagihash/pumi
   # The archive was built by release.yml of this repository, from the tag, on a hosted runner.
   gh attestation verify "pumi_${VER}_linux_amd64.tar.gz" -R yagihash/pumi \
     --signer-workflow yagihash/pumi/.github/workflows/release.yml \
     --source-ref "refs/tags/v$VER" --deny-self-hosted-runners
   sha256sum --ignore-missing -c "pumi_${VER}_checksums.txt"   # on macOS: shasum -a 256 --ignore-missing -c
   scp "pumi_${VER}_linux_amd64.tar.gz" tuna:/tmp/
   ```

   Do not go on if any of them fails. Read the [CHANGELOG](../CHANGELOG.md) for changes to the configuration or the unit.

2. On the host, unpack it and check the configuration with the new binary:

   ```sh
   VER=0.2.0
   cd "$(mktemp -d)"
   tar xzf "/tmp/pumi_${VER}_linux_amd64.tar.gz"
   "./pumi_${VER}_linux_amd64/pumi" -version
   sudo "./pumi_${VER}_linux_amd64/pumi" -config /etc/pumi/config.json -check
   diff "./pumi_${VER}_linux_amd64/pumi.service" /etc/systemd/system/pumi.service
   ```

   If the unit differs, install it too, keeping the old one:

   ```sh
   sudo cp -p /etc/systemd/system/pumi.service /etc/systemd/pumi.service.prev
   sudo install -m 0644 "./pumi_${VER}_linux_amd64/pumi.service" /etc/systemd/system/pumi.service
   sudo systemctl daemon-reload
   ```

3. Swap the binary and restart (this waits for running jobs; see above):

   ```sh
   sudo cp -p /usr/local/bin/pumi /usr/local/bin/pumi.prev
   sudo install -m 0755 -o root -g root "./pumi_${VER}_linux_amd64/pumi" /usr/local/bin/pumi
   sudo systemctl restart pumi
   journalctl -u pumi -o cat -n 50
   ```

   `pumi starting` shows the new `version`, and each target logs `scale set ready` and `listening for jobs`.

4. If it does not work, go back (the unit too, if step 2 replaced it):

   ```sh
   sudo install -m 0755 /usr/local/bin/pumi.prev /usr/local/bin/pumi
   sudo install -m 0644 /etc/systemd/pumi.service.prev /etc/systemd/system/pumi.service && sudo systemctl daemon-reload
   sudo systemctl restart pumi
   ```

   Delete `/tmp/pumi_*.tar.gz`, `/usr/local/bin/pumi.prev` and `/etc/systemd/pumi.service.prev` once the new version has
   run for a while.

The release archives hold the binary, `pumi.service` and `config.example.json` only. The VM scripts
(`deploy/vm/`, `deploy/pumi-vm-rebuild.*`) and the host's firewall (`deploy/host/`) come from a checkout of the same
tag; see [Rebuilding the Runner VM](#rebuilding-the-runner-vm) and
[The host's firewall](../README.md#the-hosts-firewall). To see whether the firewall's rules changed with a release, in
the checkout of its tag on the host:

```sh
sudo head -3 /etc/pumi/host-firewall.nft   # the settings of the last run: BRIDGE, HOST_DNS
env BRIDGE=incusbr0 HOST_DNS= sh deploy/host/firewall.sh print | sudo diff - /etc/pumi/host-firewall.nft
```

If they differ, run `firewall.sh` again with the same settings (`sudo env BRIDGE=... HOST_DNS=... sh
deploy/host/firewall.sh`: it replaces the rules in one step, without a moment in which they are off), and
`sudo sh deploy/host/check-firewall.sh` after it.

## Renewing the App key

The App key exists only as the sealed credential: there is no copy in plain text anywhere, and none is kept. If the
credential is lost or cannot be decrypted, make a new key. Do this also to rotate the key.

The credential is bound to PCR 7 (the Secure Boot state). An update of the firmware or of the dbx (the revocation list,
for example by `fwupd` or a package update) changes PCR 7, and then the credential cannot be decrypted and pumi does not
start. Plan such updates together with a renewal of the key.

### When pumi does not start: is it PCR 7?

```sh
systemctl status pumi
journalctl -u pumi -b -n 50
```

A credential that cannot be decrypted makes systemd fail before pumi runs: the status shows
`(code=exited, status=243/CREDENTIALS)`, and the journal has `pumi.service: Failed to set up credentials: ...` from
systemd (not a JSON line from pumi), with a TPM2 error after it (the wording depends on the systemd version). systemd
keeps restarting it every 15 s (`Restart=on-failure`). To be sure, decrypt it by hand:

```sh
sudo systemd-creds decrypt --name=github-app-key /etc/credstore.encrypted/pumi-github-app-key - >/dev/null && echo OK
sudo systemd-analyze pcrs 7
mokutil --sb-state
```

If the decryption fails, the credential cannot be recovered: renew the key as below. A JSON line from pumi with an error
about the key or a `401` from GitHub, while the decryption works, means the key itself is wrong (for example, deleted
from the App): renew it too.

### Renewing

1. In the App's settings (GitHub → Settings → Developer settings → GitHub Apps → the App → Edit → General → Private keys),
   "Generate a private key". The browser downloads a PEM. Note the SHA256 fingerprint GitHub shows next to the new key.
2. Check the fingerprint of the PEM on the machine it was downloaded to; it must be the one GitHub shows:

   ```sh
   openssl rsa -in ~/Downloads/<app>.<date>.private-key.pem -pubout -outform DER | openssl sha256 -binary | openssl base64
   ```

3. Copy it to the host's `/dev/shm` (memory, not disk), then delete it on that machine (and empty the trash):

   ```sh
   ssh tuna 'umask 077 && cat > /dev/shm/pumi-app-key.pem' < ~/Downloads/<app>.<date>.private-key.pem
   rm ~/Downloads/<app>.<date>.private-key.pem
   ```

4. On the host, seal it beside the current credential, check that it decrypts to the same key, and delete the PEM:

   ```sh
   sudo systemd-creds encrypt --with-key=tpm2 --tpm2-pcrs=7 --name=github-app-key \
     /dev/shm/pumi-app-key.pem /etc/credstore.encrypted/pumi-github-app-key.new
   sudo systemd-creds decrypt --name=github-app-key /etc/credstore.encrypted/pumi-github-app-key.new - |
     openssl rsa -pubout -outform DER | openssl sha256 -binary | openssl base64
   rm /dev/shm/pumi-app-key.pem
   ```

   The fingerprint must be the one of step 2. `--name` must be `github-app-key`, the name in `LoadCredentialEncrypted=`
   of the unit; a credential sealed with another name does not decrypt under it.

5. Put it in place and restart pumi (this waits for running jobs; see above):

   ```sh
   sudo mv /etc/credstore.encrypted/pumi-github-app-key.new /etc/credstore.encrypted/pumi-github-app-key
   sudo systemctl restart pumi
   journalctl -u pumi -o cat -n 50
   ```

   Each target logs `scale set ready` and `listening for jobs`.

6. In the App's settings, delete the old key (the one whose fingerprint is not that of step 2). Do not write the
   fingerprints down in this repository.

## Adding and removing targets

The App (Administration: read and write, Metadata: read) must be installed on a repository for pumi to serve it:
GitHub → Settings → Applications → Installed GitHub Apps → the App → Configure → Repository access. For a public repository, set its approval
policy first: Settings → Actions → General → "Require approval for all external contributors". Without it, pumi does
not serve the repository as an auto target, and warns about it on start and every hour if it is in `targets`
(`journalctl -u pumi -o cat | grep 'approval'`).

### With `auto_targets`

- To add a repository: add it to the App's installation. pumi serves `auto_targets.scale_set` in it within
  `auto_targets.refresh_minutes`, without a restart; the journal logs `scale set ready` and `listening for jobs` with its
  `repository`.
- To remove one: add it to `auto_targets.exclude`, check and restart (below); on start pumi deletes its scale set
  (`deleted the scale set of an excluded repository`). Then remove it from the installation, if it should be gone for
  good. Removing it from the installation first also stops serving it, but the App then cannot reach it, and the scale
  set is left on GitHub (`cannot delete the scale set of a removed target ...`). To delete it then, add the repository
  to `exclude`, restart pumi, add the repository back to the installation, and restart pumi again (or run
  `pumi delete-scale-set` as below), then remove it from the installation.

### With `targets`

Edit the configuration, check it, and restart pumi (this waits for running jobs; see above):

```sh
sudo cp -p /etc/pumi/config.json /etc/pumi/config.json.prev
sudoedit /etc/pumi/config.json
sudo /usr/local/bin/pumi -config /etc/pumi/config.json -check && sudo systemctl restart pumi
journalctl -u pumi -o cat -n 50
```

A target is `{"repository": "owner/name", "scale_set": "...", "min_idle": 0, "max_runners": 2}`; see the
[README](../README.md#configuration). If `-check` fails, pumi is not restarted: fix the file, or put `config.json.prev` back.
A pumi that is started with a configuration `-check` refuses exits with status 78, and systemd does not start it again
(`RestartPreventExitStatus=78`): `systemctl status pumi` shows `status=78/CONFIG` until the file is fixed and pumi is
started. After any other failure systemd starts pumi again every 15 s, as before.

`-check` does not ask GitHub. Each target that started logs `scale set ready` and `listening for jobs`; one that could
not be started (a mistyped repository, one the App is not installed on) logs `start target; trying again` at ERROR,
while the others are served and pumi keeps running. Look for it after the restart:

```sh
journalctl -u pumi -o cat --since -5min | grep '"level":"ERROR"'
```

pumi does not delete the scale set of a target taken out of `targets`. After the restart, delete it with
`pumi delete-scale-set`, which reads the key through systemd as the service does:

```sh
sudo systemd-run --pipe --wait --collect -p User=pumi -p Group=pumi \
  -p LoadCredentialEncrypted=github-app-key:/etc/credstore.encrypted/pumi-github-app-key \
  /usr/local/bin/pumi delete-scale-set -config /etc/pumi/config.json -repository owner/name -scale-set tuna-test
```

It refuses a scale set that is still a target (restart pumi first), one that a listener holds, and one with registered
runners unless `-force` is given. Remove the repository from the App's installation afterwards, if pumi should not reach
it any more.

## Rebuilding the Runner VM

`pumi-vm-rebuild.timer` rebuilds the VM early on Sundays; how it works is in the
[README](../README.md#rebuilding-the-runner-vm). To install or update the scripts, from a checkout of the tag that is
installed (`pumi -version`):

```sh
git clone https://github.com/yagihash/pumi.git && cd pumi && git checkout v<version>
sudo install -D -m 0755 deploy/vm/rebuild.sh /usr/local/lib/pumi/rebuild.sh
sudo install -D -m 0644 deploy/vm/provision.sh /usr/local/lib/pumi/provision.sh
sudo install -m 0644 deploy/pumi-vm-rebuild.service deploy/pumi-vm-rebuild.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now pumi-vm-rebuild.timer
```

To rebuild now (it stops pumi while it swaps the VMs, which waits for running jobs up to `drain_timeout_seconds`, and returns when done):

```sh
sudo systemctl start pumi-vm-rebuild.service
journalctl -u pumi-vm-rebuild -n 100
systemctl list-timers pumi-vm-rebuild.timer
```

The last line of a rebuild that went well is `rebuild.sh: done: pumi-runner has been rebuilt`. Then check the VM and
the containers' network (from the checkout; the check pulls `docker.io/library/python:3.13-alpine` into the VM):

```sh
sudo incus list pumi-runner
sudo incus exec pumi-runner -- sh < deploy/vm/check-isolation.sh
```

If it failed:

- While building (`building pumi-runner-next failed`): nothing has changed. Read the journal, fix the cause (for example
  `/etc/pumi/vm-rebuild.env`), and run it again.
- While switching (`switching to the new VM failed; going back to the old one`): the old VM is back as `pumi-runner` and
  pumi was started again. Check with `sudo incus list` and `systemctl status pumi`.
- `pumi-runner-old exists, left by an earlier rebuild`: a rebuild was killed while it switched the VMs. See which VM works
  (`sudo incus list`, `sudo incus exec <vm> -- podman info`), make that one `pumi-runner`, delete the other
  (`sudo incus delete --force pumi-runner-old`), and start pumi.
- `pumi-runner has been rebuilt and pumi started, but pumi-runner-old could not be deleted`: delete it,
  `sudo incus delete --force pumi-runner-old`.

## Runner logs in the VM

The runner image prints the runner's diagnostic log to stdout too (`ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT`), and podman
sends the output of each container to the journal of the Runner VM. So the VM's journal holds, for each job, the
diagnostic log of its runner, with the payloads of the job's events (for example the body of a pull request). It tells
why a runner failed, for example one that crashed while it prepared a job.

`provision.sh` keeps the journal on disk for 7 days (`/etc/systemd/journald.conf.d/50-pumi.conf` in the VM:
`Storage=persistent`, `MaxRetentionSec=7day` in files of one day, and at most 2G). A
[rebuild](#rebuilding-the-runner-vm) deletes the old VM with its journal, so the logs from before the last rebuild are
gone too.

To read the log of a runner (the name of its container, `<scale_set>-<ID>-<random>`; `podman ps -a` lists those still
there, and pumi's journal logs `runner started` with the name):

```sh
sudo incus exec pumi-runner -- journalctl CONTAINER_NAME=<runner name>
sudo incus exec pumi-runner -- journalctl CONTAINER_NAME=<runner name> --since '2026-12-20 03:00'
sudo incus exec pumi-runner -- journalctl --disk-usage
```

The VM's clock is in UTC: give `--since` and `--until` in UTC, and read the times shown as UTC.

## AppArmor profile of the runners

`provision.sh` loads an AppArmor profile, `pumi-runner` (`/etc/apparmor.d/pumi-runner` in the VM), and makes it podman's
default (`apparmor_profile` in `/etc/containers/containers.conf.d/50-pumi.conf`). It is podman's default profile
(`containers-default-0.66.0` of containers/common v0.66.0) with rules added that allow signals and ptrace between
stacked labels; nothing else is looser.

Why: on Ubuntu 26.04 (kernel 7.0, AppArmor 5) the label of a process in a container is stacked with crun's profile, for
example `containers-default-0.66.0//&crun`. The default profile allows signals only with a peer of its own plain name, so
every signal inside the container is denied (`kill: Permission denied`), even one to the process itself. The .NET runner
then crashes now and then: the GC fails to stop its threads and calls `abort()`, and the SIGABRT of `abort()` is denied
too. `kill` and `timeout` in jobs, and the runner cancelling a job's processes, are denied the same way.

A stacked label lists its profiles in the order of their names: `containers-default-…` comes before `crun`, but
`pumi-runner` comes after it, so a runner (started with `--init`) runs as `crun//&pumi-runner`. That is why the profile
allows `peer=*//&pumi-runner` as well as `peer=pumi-runner//&*`.

`provision.sh` checks this at its end: the profile is loaded, and a container started as pumi starts runners can signal
a child and itself. It fails otherwise. To check by hand in the VM (`<image>` is `runner.image`):

```sh
sudo incus exec pumi-runner -- grep pumi-runner /sys/kernel/security/apparmor/profiles
sudo incus exec pumi-runner -- podman run --rm --init --pull=never --userns=auto --cap-drop=all \
  --security-opt=no-new-privileges --user runner <image> \
  bash -c 'cat /proc/self/attr/current; echo; sleep 30 & kill -TERM $!; echo "kill child rc=$?"; trap "echo got USR1" USR1; kill -USR1 $$; echo "kill self rc=$?"'
```

It should print `crun//&pumi-runner (enforce)`, `kill child rc=0`, `got USR1` and `kill self rc=0`.

When could it go: containers/container-libs fixed the default profile (PR 919, `peer=<name>//&*`). Once a podman with
that fix reaches Ubuntu, the default profile may do: its name sorts before `crun`, so its stacked label should be
`<name>//&crun`, which that rule matches. But the same rule alone did not match `crun//&pumi-runner`, and the order of
the names decides it, so before removing `pumi-runner` from `provision.sh`, check the default profile on a VM with that
podman: run the commands above with `--security-opt apparmor=<the default profile>`, and see that no signal is denied.

## Switching the runner image

`ghcr.io/yagihash/pumi-runner` is the official runner image with basic commands added (see the
[README](../README.md#runner-image)); `.github/workflows/runner-image.yml` pushes it from main and attests it.

### Once, after the first push

GHCR makes a new package private, and the Runner VM would then need a token to pull it. Make it public: GitHub → the
profile → Packages → `pumi-runner` → Package settings → Danger Zone → Change visibility → Public. The `podman pull` in the
Runner VM below (with no login) shows that it worked.

### Checking the image's provenance

The workflow attests each digest it pushes, and pushes the attestation to the registry beside the image. The digest is in
the summary of the workflow's run; the one the Runner VM has is

```sh
sudo incus exec pumi-runner -- podman image inspect --format '{{.Digest}}' ghcr.io/yagihash/pumi-runner:latest
```

To check it (on any machine with `gh`):

```sh
DIGEST=sha256:...   # the digest above
gh attestation verify "oci://ghcr.io/yagihash/pumi-runner@${DIGEST}" --repo yagihash/pumi \
  --signer-workflow yagihash/pumi/.github/workflows/runner-image.yml \
  --source-ref refs/heads/main --deny-self-hosted-runners
```

It reads the attestation from GitHub's API; `--bundle-from-oci` reads the one in the registry instead. With
`runner.verify` (below), pumi does this by itself on every pull.

### Using it on the host

Change `runner.image` and restart pumi (this waits for running jobs; see above):

```sh
sudo incus exec pumi-runner -- podman pull ghcr.io/yagihash/pumi-runner:latest   # fails while the package is private
sudo cp -p /etc/pumi/config.json /etc/pumi/config.json.prev
sudoedit /etc/pumi/config.json   # "runner": {"image": "ghcr.io/yagihash/pumi-runner:latest", ...}
sudo /usr/local/bin/pumi -config /etc/pumi/config.json -check && sudo systemctl restart pumi
journalctl -u pumi -o cat -n 50
```

Set `IMAGE=ghcr.io/yagihash/pumi-runner:latest` in `/etc/pumi/vm-rebuild.env` too, so that the weekly rebuild of the VM
pulls the same image. pumi pulls `latest` again every `image_refresh_hours`, so new builds reach the runners without a
restart. To go back, put `config.json.prev` back (and `IMAGE` in `vm-rebuild.env`), check and restart.

pumi's own CI (`.github/workflows/ci.yml`) counts on `gh` and `shellcheck` in this image on `pumi-small`. Before going
back to the official image, which has neither, delete `PUMI_SMALL_RUNNER` (`gh variable delete PUMI_SMALL_RUNNER -R
yagihash/pumi`) so that those jobs run on hosted runners, as in [Falling back to hosted runners](#falling-back-to-hosted-runners).

### Verifying it in pumi

With `runner.verify`, pumi starts runners only from a digest whose build provenance it verified (see the
[README](../README.md#verifying-the-runner-image)). gh must be on the host (`gh --version`), from GitHub's package. Add
to `runner`:

```json
"verify": {
  "repository": "yagihash/pumi",
  "signer_workflow": "yagihash/pumi/.github/workflows/runner-image.yml",
  "source_ref": "refs/heads/main"
}
```

then check and restart as above, and look for the result:

```sh
journalctl -u pumi -o cat --since -5min | grep -E '"msg":"(runner image|no verified runner image|runner started)'
```

- `runner image verified`: `digest` is the digest verified, `runner_image` what runners start from
  (`ghcr.io/yagihash/pumi-runner@sha256:...`), `source_digest` the commit it was built from. `runner started` records
  show the same `image`.
- `runner image not verified; runners keep starting from the image verified before` (ERROR): a new pull failed the
  check, or could not be checked. `error` says why (the output of gh); runners keep the digest in `runner_image`.
- `no verified runner image; ...` (ERROR): nothing could be verified since pumi started. No runners start, and jobs wait
  in the queue; pumi tries again after 30 seconds, then less and less often, up to every 10 minutes. Check by hand with the `gh attestation verify` above, and see that
  the host reaches `ghcr.io`, `tuf-repo-cdn.sigstore.dev` and `tuf-repo.github.com`.

gh's configuration and TUF cache are in `/var/lib/pumi/gh/`; deleting the directory is harmless (gh fetches the TUF
metadata again). To stop verifying, remove `verify` and restart: runners then start from `runner.image` by its tag.

## Falling back to hosted runners

If the host or pumi is down, jobs on pumi's scale sets wait in the queue (up to 24 hours) instead of failing. Workflows
choose the runner of a job by a repository variable, `runs-on: ${{ vars.GATE_RUNNER || 'ubuntu-latest' }}`: with
`GATE_RUNNER` set (for example to `pumi-small`), the job runs on pumi; without it, on a hosted runner. To fall back,
delete the variable in each repository that uses it:

```sh
gh variable list -R yagihash/rivus
gh variable delete GATE_RUNNER -R yagihash/rivus
gh variable delete GATE_RUNNER -R yagihash/rivus-bench
```

`runs-on` is read when a job is queued, so the jobs already waiting for pumi stay there. Cancel those runs and run them
again (`gh run list -R <repo> --status queued` and `--status in_progress`, `gh run cancel <id> -R <repo>`,
`gh run rerun <id> -R <repo>`); check that
the new jobs run on a hosted runner. A workflow that names a pumi scale set in `runs-on` directly cannot fall back this way:
change the workflow.

When pumi works again (`listening for jobs` for each target), set the variable back:
`gh variable set GATE_RUNNER -R <repo> --body pumi-small`.

## Checks at a glance

| what | how |
|---|---|
| Is pumi running? Why did it stop? | `systemctl status pumi` |
| What did it do? | `journalctl -u pumi -o cat -f` (JSON lines: `scale set ready`, `listening for jobs`, `runner started`, `stats`, errors) |
| Load and waits, every minute | `journalctl -u pumi -o cat --since -10min \| grep '"msg":"stats'` (see [Measuring](../README.md#measuring)) |
| Does the key decrypt? | `sudo systemd-creds decrypt --name=github-app-key /etc/credstore.encrypted/pumi-github-app-key - >/dev/null && echo OK` |
| Is the configuration valid? | `sudo /usr/local/bin/pumi -config /etc/pumi/config.json -check` |
| Runner containers in the VM | `sudo incus exec pumi-runner -- podman ps -a` (names `<scale_set>-<ID>-<random>`, labels `pumi.repository`, `pumi.scale_set`) |
| A runner's own log | `sudo incus exec pumi-runner -- journalctl CONTAINER_NAME=<runner name>` (kept 7 days; see [Runner logs in the VM](#runner-logs-in-the-vm)) |
| Is the VM up? | `sudo incus list pumi-runner` |
| The host's firewall for the VM | `systemctl status pumi-firewall`, `sudo nft list table inet pumi_host` (the counters count what was dropped), and `sudo sh deploy/host/check-firewall.sh` from a checkout, which probes from the VM (about a minute; see [The host's firewall](../README.md#the-hosts-firewall)) |
| The containers' AppArmor profile | `sudo incus exec pumi-runner -- grep pumi-runner /sys/kernel/security/apparmor/profiles` (see [AppArmor profile of the runners](#apparmor-profile-of-the-runners)) |
| Runners pumi has registered | `sudo ls -l /var/lib/pumi/runners/` (one JSON file per runner; files of runners pumi no longer tracks are retried every 10 minutes) |
| The runner image in use | `sudo incus exec pumi-runner -- podman images --digests` and `runner.image` of the configuration; with `runner.verify`, the last `runner image verified` record of the journal (`runner_image`) |
| The VM rebuild | `systemctl list-timers pumi-vm-rebuild.timer`, `journalctl -u pumi-vm-rebuild` |
| GitHub's view | the repository's Settings → Actions → Runners: the scale sets and their runners, and the jobs waiting for them |
| Public repositories that let fork pull requests run without approval | `journalctl -u pumi -o cat --since -70min \| grep '"level":"WARN"' \| grep approval` (skipped as auto targets; only warned about in `targets`) |
| How long jobs waited | `scripts/job-times.sh -R owner/name -l pumi-small -l ubuntu-latest -s 2026-12-01` |
