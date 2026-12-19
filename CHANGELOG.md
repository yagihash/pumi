# Changelog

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
