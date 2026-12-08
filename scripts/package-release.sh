#!/usr/bin/env bash
set -euo pipefail

go_cmd=${GO:-go}
repository=${UPLINK_RELEASE_REPO:-haha-systems/uplink}
if [[ ! $repository =~ ^[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+$ ]]; then
  echo "UPLINK_RELEASE_REPO must be a GitHub owner/repository" >&2
  exit 1
fi

version=$(CGO_ENABLED=0 "$go_cmd" run -mod=readonly . version)
if [[ ! $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Invalid Uplink release version" >&2
  exit 1
fi
if [[ ${GITHUB_REF_TYPE:-} == tag && ${GITHUB_REF_NAME:-} != "v$version" ]]; then
  echo "The release tag must match uplink version v$version" >&2
  exit 1
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/Formula"
artifacts=()
for os in darwin linux; do
  for arch in arm64 amd64; do
    name="uplink_${version}_${os}_${arch}"
    mkdir "$work/$name"
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" "$go_cmd" build -mod=readonly -trimpath -o "$work/$name/uplink" .
    cp README.md SECURITY.md BENCHMARKS.md RELEASE.md "$work/$name/"
    mkdir "$work/$name/examples"
    cp examples/config.toml "$work/$name/examples/"
    if [[ $os == darwin ]]; then
      cp examples/com.uplink.server.plist "$work/$name/examples/"
    fi
    for file in LICENSE NOTICE THIRD_PARTY_NOTICES; do
      if [[ -f $file && ! -L $file ]]; then
        cp "$file" "$work/$name/"
      fi
    done
    ./bin/tools/cyclonedx-gomod bin -json -std -noserial -notimestamp -version "v$version" \
      -output "$work/$name.cdx.json" "$work/$name/uplink"
    COPYFILE_DISABLE=1 tar -czf "$work/$name.tar.gz" -C "$work" "$name"
    artifacts+=("$name.tar.gz" "$name.cdx.json")
  done
done

sha256() {
  if command -v sha256sum >/dev/null; then
    sha256sum "$@"
  else
    shasum -a 256 "$@"
  fi
}

digest() {
  sha256 "$work/uplink_${version}_$1.tar.gz" | cut -d ' ' -f 1
}

sed -e "s|@REPO@|$repository|g" \
  -e "s/@VERSION@/$version/g" \
  -e "s/@DARWIN_ARM64@/$(digest darwin_arm64)/g" \
  -e "s/@DARWIN_AMD64@/$(digest darwin_amd64)/g" \
  -e "s/@LINUX_ARM64@/$(digest linux_arm64)/g" \
  -e "s/@LINUX_AMD64@/$(digest linux_amd64)/g" \
  packaging/uplink.rb.in > "$work/Formula/uplink.rb"
artifacts+=("Formula/uplink.rb")

(cd "$work" && sha256 "${artifacts[@]}" > SHA256SUMS)
mkdir -p dist/Formula
for file in "${artifacts[@]}" SHA256SUMS; do
  mv "$work/$file" "dist/$file"
done
printf 'Prepared Uplink v%s candidate artifacts in dist/\n' "$version"
