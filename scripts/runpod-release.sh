#!/usr/bin/env bash
# Build a static release archive on a native Linux runner.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
tag=${1:?Usage: scripts/runpod-release.sh v0.16.1-runpod.N}
[[ "$tag" =~ ^v0\.16\.1-runpod\.[1-9][0-9]*$ ]] || { echo 'Invalid RunPod release tag' >&2; exit 1; }
[[ $(uname -s) == Linux ]] || { echo 'Linux runner required' >&2; exit 1; }
case $(uname -m) in
    x86_64) arch=amd64 ;;
    aarch64) arch=arm64 ;;
    *) echo 'Unsupported architecture' >&2; exit 1 ;;
esac

revision=$(git rev-parse HEAD)
# Keep upstream module paths: changing the repository owner does not change Go imports.
export CGO_ENABLED=1
export CGO_LDFLAGS_ALLOW='-l:libz.a'
make STATIC=1 VERSION="$tag" REVISION="$revision" GO_BUILD_FLAGS=-trimpath build

stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
for binary in soci soci-snapshotter-grpc; do
    install -m 0755 "out/$binary" "$stage/$binary"
    # A successful native invocation catches loader/architecture problems as well.
    version_output=$("$stage/$binary" --version)
    printf '%s\n' "$version_output"
    [[ "$version_output" == *"$tag"* && "$version_output" == *"$revision"* ]]
    if readelf -l "$stage/$binary" | grep -q 'INTERP'; then
        echo "$binary is not a static binary" >&2
        exit 1
    fi
done
install -m 0644 NOTICE.md THIRD_PARTY_LICENSES "$stage/"
mkdir -p release
archive="soci-snapshotter-${tag#v}-linux-${arch}-static.tar.gz"
tar -C "$stage" -czf "release/$archive" NOTICE.md THIRD_PARTY_LICENSES soci soci-snapshotter-grpc
(
    cd release
    sha256sum "$archive" > "$archive.sha256sum"
    sha256sum -c "$archive.sha256sum"
)
# Check exactly the four upstream-compatible archive members.
diff -u <(printf '%s\n' NOTICE.md THIRD_PARTY_LICENSES soci soci-snapshotter-grpc | sort) \
    <(tar -tzf "release/$archive" | sort)
