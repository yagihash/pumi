#!/usr/bin/env bash
# Builds the release archives into dist/ (used by release.yml for a tag, and by ci.yml's release-build on pull requests as a check).
#
# Usage: scripts/build-release-archives.sh <version without v, e.g. 1.2.3> [<commit>]
#
# Targets: linux/amd64 (tuna) and linux/arm64. No cgo: static binaries, cross-built from one machine.
# Each archive holds pumi's LICENSE and the license texts of what is linked into the binary of that target
# (MIT / BSD / Apache-2.0 ask for the license text with a binary distribution):
#   - modules: files whose names start with LICENSE, LICENCE, COPYING, NOTICE or PATENTS
#   - Go's standard library: $(go env GOROOT)/LICENSE and PATENTS
# A module without a license file fails the build (rather than shipping without it).
set -euo pipefail

ver="${1:?usage: build-release-archives.sh <version without v> [<commit>]}"
commit="${2:-$(git rev-parse HEAD)}"

goroot="$(go env GOROOT)"
go_license=""
for d in "${goroot}" "${goroot}/.."; do
  if [ -f "${d}/LICENSE" ]; then go_license="${d}/LICENSE"; break; fi
done
if [ -z "${go_license}" ]; then
  echo "no LICENSE of Go found under ${goroot}" >&2
  exit 1
fi

rm -rf build dist
mkdir -p dist

# Stop the build when a dependency linked into the binary has a copyleft or unknown license (go-licenses' categories):
#   restricted (GPL, LGPL, AGPL), reciprocal (MPL, EPL, CDDL), forbidden (no license, CC-BY-NC), unknown.
# renovate: datasource=go depName=github.com/google/go-licenses/v2
go_licenses_version=v2.0.1
tools="$(mktemp -d)"
trap 'rm -rf "${tools}"' EXIT
GOBIN="${tools}" go install "github.com/google/go-licenses/v2@${go_licenses_version}"

for target in linux/amd64 linux/arm64; do
  export GOOS="${target%/*}" GOARCH="${target#*/}" CGO_ENABLED=0
  name="pumi_${ver}_${GOOS}_${GOARCH}"
  work="build/${name}"
  "${tools}/go-licenses" check ./cmd/pumi --disallowed_types=forbidden,restricted,reciprocal,unknown
  mkdir -p "${work}/THIRD_PARTY_LICENSES/go"
  go build -trimpath -ldflags "-s -X main.version=${ver} -X main.commit=${commit}" -o "${work}/pumi" ./cmd/pumi
  cp LICENSE "${work}/LICENSE"
  cp deploy/pumi.service deploy/config.example.json "${work}/"
  cp "${go_license}" "${work}/THIRD_PARTY_LICENSES/go/LICENSE"
  if [ -f "${goroot}/PATENTS" ]; then cp "${goroot}/PATENTS" "${work}/THIRD_PARTY_LICENSES/go/PATENTS"; fi
  go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/pumi | sort -u |
    while read -r mod dir; do
      dest="${work}/THIRD_PARTY_LICENSES/${mod}"
      mkdir -p "${dest}"
      found=0
      for f in "${dir}"/*; do
        case "$(basename "$f")" in
          LICENSE* | LICENCE* | COPYING* | NOTICE* | PATENTS*)
            cp "$f" "${dest}/"
            found=1
            ;;
        esac
      done
      if [ "$found" -eq 0 ]; then
        echo "no license file in ${mod}" >&2
        exit 1
      fi
    done
  # Reproducible archive: fixed order, owner and modification time.
  tar --sort=name --owner=0 --group=0 --numeric-owner --mtime='@0' -C build -cf - "${name}" | gzip -n > "dist/${name}.tar.gz"
done

(cd dist && sha256sum ./*.tar.gz > "pumi_${ver}_checksums.txt")
cat dist/*_checksums.txt
