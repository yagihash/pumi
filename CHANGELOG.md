# Changelog

## [v0.5.2](https://github.com/yagihash/pumi/compare/v0.5.1...v0.5.2) - 2027-01-01

### Features
- Log the peak memory and CPU time of runners when they are removed by @yagihash in https://github.com/yagihash/pumi/pull/37
### Bug Fixes
- Count runners with a job as busy before job started comes by @yagihash in https://github.com/yagihash/pumi/pull/35
### Dependencies
- chore(deps): update github actions by @renovate[bot] in https://github.com/yagihash/pumi/pull/34

## [v0.5.1](https://github.com/yagihash/pumi/compare/v0.5.0...v0.5.1) - 2026-12-24

### Bug Fixes
- Fix the findings of a full review, and add a firewall for the host by @yagihash in https://github.com/yagihash/pumi/pull/32

## [v0.5.0](https://github.com/yagihash/pumi/compare/v0.4.0...v0.5.0) - 2026-12-20

### Features
- Drain running jobs before stopping on SIGTERM by @yagihash in https://github.com/yagihash/pumi/pull/30
### Bug Fixes
- Wait for the Runner VM and GitHub to be ready on start by @yagihash in https://github.com/yagihash/pumi/pull/29

## [v0.4.0](https://github.com/yagihash/pumi/compare/v0.3.0...v0.4.0) - 2026-12-19

### Features
- Publish a runner image with basic commands as ghcr.io/yagihash/pumi-runner by @yagihash in https://github.com/yagihash/pumi/pull/22
- Verify the runner image's build provenance and run runners by digest by @yagihash in https://github.com/yagihash/pumi/pull/27
### Bug Fixes
- Wait for the runner of a completed job to exit before removing it by @yagihash in https://github.com/yagihash/pumi/pull/23
- VM: use an AppArmor profile that lets signals through in runner containers by @yagihash in https://github.com/yagihash/pumi/pull/28
### Other changes
- Remove cicd-sensor/cicd-sensor-action by @yagihash in https://github.com/yagihash/pumi/pull/19
- Let light CI jobs run on pumi-small with a repository variable by @yagihash in https://github.com/yagihash/pumi/pull/21
- Drop the pumi- prefix from runner names by @yagihash in https://github.com/yagihash/pumi/pull/24
- Keep the Runner VM's journal (runner diagnostic logs) for 7 days by @yagihash in https://github.com/yagihash/pumi/pull/25
- Remove the install-gh and install-shellcheck actions from CI by @yagihash in https://github.com/yagihash/pumi/pull/26

## [v0.3.0](https://github.com/yagihash/pumi/compare/v0.2.0...v0.3.0) - 2026-12-19

### Features
- Rebuild the Runner VM every week by @yagihash in https://github.com/yagihash/pumi/pull/12
- Serve every repository the App is installed on (auto_targets) by @yagihash in https://github.com/yagihash/pumi/pull/15
- Log stats every minute and runner startup times; add a job wait script by @yagihash in https://github.com/yagihash/pumi/pull/13
### Bug Fixes
- Keep runner containers in the VM from reaching each other by @yagihash in https://github.com/yagihash/pumi/pull/14
- delete-scale-set: do not warn about the session gone with the deleted scale set by @yagihash in https://github.com/yagihash/pumi/pull/17
### Other changes
- docs: add an operations guide by @yagihash in https://github.com/yagihash/pumi/pull/18

## [v0.2.0](https://github.com/yagihash/pumi/compare/v0.1.0...v0.2.0) - 2026-12-19

### Features
- Allow the same scale set name in targets of different repositories by @yagihash in https://github.com/yagihash/pumi/pull/8
- feat: add delete-scale-set subcommand by @yagihash in https://github.com/yagihash/pumi/pull/9
### Bug Fixes
- Do not repeat the repository key in the job started log by @yagihash in https://github.com/yagihash/pumi/pull/7
- Retry removing leftover runner registrations while pumi runs by @yagihash in https://github.com/yagihash/pumi/pull/11

## [v0.1.0](https://github.com/yagihash/pumi/commits/v0.1.0) - 2026-12-19

### Features
- feat: runner scale set controller with podman runners in an Incus VM by @yagihash in https://github.com/yagihash/pumi/pull/6
### Other changes
- ci: use a ghmint token for tagpr by @gh-infra-apply[bot] in https://github.com/yagihash/pumi/pull/3
- ci: use a ghmint token for tagpr by @yagihash in https://github.com/yagihash/pumi/pull/4
