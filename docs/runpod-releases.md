# RunPod SOCI releases

Repository: https://github.com/runpod/soci-snapshotter
Maintained branch: `runpod/release-0.16.1`.

This branch starts at upstream `v0.16.1` and backports
[upstream #2113](https://github.com/awslabs/soci-snapshotter/pull/2113),
commit `d53f9134768dbb316ceaaa864b4ec8d12738a656`. It fixes deletion of an
id-mapped mount closing a reader still needed by shared lazy layers.
Go module paths remain upstream's.

## Build and publish

The **RunPod release** workflow builds on branch pushes and pull requests.
Native Linux amd64 and arm64 runners run the shared-reader race regressions,
build static binaries with Go 1.27.5, check their version and revision, and
verify the archive layout and checksums. Branch builds produce temporary
Actions artifacts, not release download URLs.

To publish a new version, tag a reviewed commit on the maintained branch:

```sh
git switch runpod/release-0.16.1
git tag -a v0.16.1-runpod.1 -m 'SOCI v0.16.1 with shared-reader backport'
git push origin v0.16.1-runpod.1
```

Increment the suffix for subsequent releases. Do not move published tags.
After both architecture builds succeed, the workflow creates a draft
prerelease containing:

- `soci-snapshotter-0.16.1-runpod.1-linux-amd64-static.tar.gz`
- `soci-snapshotter-0.16.1-runpod.1-linux-arm64-static.tar.gz`
- a `.sha256sum` file for each archive
- combined `SHA256SUMS`

Each archive contains `soci`, `soci-snapshotter-grpc`, `NOTICE.md` and
`THIRD_PARTY_LICENSES` at its root. Release notes identify the source commit
and toolchain. Review the results and publish the draft in GitHub to enable
public downloads. A published prerelease also has working download URLs.

To retry an existing tag using the maintained workflow:

```sh
gh workflow run runpod-release.yml --repo runpod/soci-snapshotter \
  --ref runpod/release-0.16.1 -f tag=v0.16.1-runpod.1
```

This builds the tagged source, not the workflow branch's source. Published
release assets cannot be replaced by the workflow.

## Installation

Download the archive for your architecture and verify its SHA-256 against
the release checksums before extracting it. Pin a specific version rather
than using `/latest/` or an expiring Actions artifact URL.

Stop workloads using the snapshotter before upgrading or restarting it.
CI checks do not replace runtime testing of the packaged binaries.
