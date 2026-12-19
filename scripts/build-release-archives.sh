#!/usr/bin/env bash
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
  tar --sort=name --owner=0 --group=0 --numeric-owner --mtime='@0' -C build -cf - "${name}" | gzip -n > "dist/${name}.tar.gz"
done

(cd dist && sha256sum ./*.tar.gz > "pumi_${ver}_checksums.txt")
cat dist/*_checksums.txt
