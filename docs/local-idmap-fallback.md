# ID-mapped mounts for unindexed local images

When an unindexed image has been unpacked locally, SOCI can use containerd's
kernel ID-mapped mount handling instead of recursively changing ownership of
its root filesystem. The shared image files keep their original owners.
Containerd presents mapped lower directories to OverlayFS, and only the new
writable directory needs its owner changed during preparation.

SOCI tries the actual mapped mount on the snapshot's filesystem before choosing
this path. On success it stores the mapping in the snapshot's
`containerd.io/snapshot/soci.local-idmap` label. `Mounts` uses that saved mapping,
including after a snapshotter restart. Existing snapshots without the label
keep their existing ownership representation.

If mounting fails with EINVAL, ENOSYS, EOPNOTSUPP or EPERM, SOCI restores the
writable directory's previous owner and uses the existing recursive chown. It
logs:

```text
idmapped mounts unavailable; falling back to recursive rootfs chown
```

Other errors, including I/O failures and cancellation, fail preparation instead
of starting an expensive ownership rewrite. Parentless snapshots retain the
recursive path over their new directory. The optimization does not apply
kernel mapping to remote FUSE ancestors. The existing indexed-image path,
including its local-layer copy/chown behavior, is unchanged.

The containerd client must request UID/GID mapping labels, and the SOCI proxy
plugin must advertise `remap-ids`, as for SOCI's existing remapping support.
For example, with a suitably configured containerd:

```sh
ctr run --snapshotter soci --remap-labels \
  --uidmap 0:100000:65536 --gidmap 0:100000:65536 \
  docker.io/library/alpine:3.22 mapped-test id
```

## Tests

Run as root on Linux with mount privileges:

```sh
SOCI_REQUIRE_LOCAL_IDMAP=1 go test -race -v ./snapshot \
  -run 'Test(LocalIDMap|IDMapUnsupported)' -count=1 -args -test.root

go test ./snapshot -run '^$' -bench BenchmarkLocalIDMapPrepare \
  -benchtime=3x -count=1 -args -test.root
```

`SOCI_REQUIRE_LOCAL_IDMAP=1` makes an unsupported fast path fail the kernel-mount
test rather than skip it. `-test.root` is required by containerd's test helpers.

The tests cover one and two image layers, two mappings sharing the same image,
non-root ownership, symlinks and hardlinks, copy-up, empty writable directories
before application writes, unchanged lower-layer owners/content, persisted
mapping recovery, forced unsupported-mount fallback and its warning, and fatal
I/O/cancellation errors. The benchmark compares the same synthetic layout with
and without a successful mount probe.

## EC2 validation, 2026-12-11

Tested the RunPod release branch based on `d59ba1dd`, using a disposable
`c6id.2xlarge` in us-east-1, with no RunPod control-plane onboarding:

- Ubuntu Linux `6.8.0-1066-aws`, Go 1.26.0.
- New tests passed with race detection on ext4 and a loop-mounted XFS filesystem.
- Built the actual SOCI daemon with CGO enabled and registered it with an
  isolated containerd 2.4.2 instance.
- Ran unindexed Alpine 3.22 containers with host UID/GID offsets 100000 and
  200000. Inside-container owners remained 0; host owners of new files were
  100000 and 200000 respectively. The shared BusyBox file remained owned by
  host 0:0.
- Restarted the SOCI daemon and successfully started an existing container
  again, exercising mount recovery through the real proxy plugin.
- Ran a non-root process with two-range UID/GID mappings. Its new file appeared
  as 123:456 inside and 400123:600456 outside.

Synthetic benchmark on the host's ext4 root filesystem (warm shared image,
10,000 4-KiB files plus one 64-MiB file, three measured creates):

| Mechanism | Mean Prepare time | Allocated writable-layer bytes per create |
|---|---:|---:|
| Kernel idmapped mounts | 120.14 ms | 4,096 |
| Forced recursive chown | 30.64 s | 108,339,200 |

This is not a production-image benchmark or a cold-pull measurement. It
includes the real fast-path mount probe; the slow arm forces that probe to
report EOPNOTSUPP and then runs SOCI's actual recursive fallback.

The full snapshot suite hit `TestOverlay/Rename` with `invalid cross-device
link`. The same test failed on the unchanged `d59ba1dd` snapshot implementation
on this host. The snapshot suite passed with race detection when that one
pre-existing failing subtest was excluded:

```sh
go test -race ./snapshot -skip '^TestOverlay/Rename$' \
  -count=1 -args -test.root
```

A follow-up on a fresh equivalent host reproduced the rename failure on clean
upstream main `4b57300da58995b5780db3bfd80dfb1ee770e185`. With the same test
binary, the fully anchored `^TestOverlay$/^Rename$` subtest failed three times
with the host's default OverlayFS module setting `redirect_dir=N`, then passed
three times with `redirect_dir=Y`. The original setting was restored. This is
a host-configuration-dependent upstream failure, not an ID-mapping regression.

Both EC2 instances were terminated with devhost cleanup confirmed. The temporary
private transfer buckets were emptied and deleted.

These checks do not cover indexed remote-layer remapping, every supported
kernel/filesystem combination, or image export/commit across mapping changes.
