//go:build linux

/*
   Copyright The Soci Snapshotter Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package snapshot

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/testutil"
	"github.com/containerd/continuity/fs"
	"github.com/containerd/log"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestLocalIDMapMetadata(t *testing.T) {
	o := &snapshotter{root: t.TempDir()}
	path := o.localIDMapPath("42")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := o.readLocalIDMap("42"); err != nil || got != nil {
		t.Fatalf("missing metadata: got %v, %v", got, err)
	}
	want := localIDMap{UIDMap: "0:100000:65536", GIDMap: "0:200000:65536"}
	if err := o.writeLocalIDMap("42", want); err != nil {
		t.Fatal(err)
	}
	got, err := o.readLocalIDMap("42")
	if err != nil || got == nil || *got != want {
		t.Fatalf("round trip: got %v, %v", got, err)
	}
	if opts := got.mountOptions(); !reflect.DeepEqual(opts, []string{"uidmap=0:100000:65536", "gidmap=0:200000:65536"}) {
		t.Fatalf("unexpected options: %v", opts)
	}
	for _, invalid := range []string{`{`, `{"uidmap":"0:100000:65536"}`, `{"uidmap":"bad","gidmap":"0:200000:65536"}`} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := o.readLocalIDMap("42"); err == nil {
			t.Fatalf("accepted invalid metadata %q", invalid)
		}
	}
}

func TestIDMapUnsupported(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EINVAL, syscall.ENOSYS, syscall.EOPNOTSUPP, syscall.EPERM} {
		if !idmapUnsupported(fmt.Errorf("mount failed: %w", errno)) {
			t.Errorf("did not recognize wrapped %v", errno)
		}
	}
	for _, err := range []error{nil, syscall.EIO, syscall.ENOSPC, context.Canceled, context.DeadlineExceeded} {
		if idmapUnsupported(err) {
			t.Errorf("must not fall back to chown on %v", err)
		}
	}
}

// This exercises real kernel mounts on both single- and multi-layer images,
// with two different mappings sharing the very same unmodified image layers.
func TestLocalIDMapMounts(t *testing.T) {
	testutil.RequiresRoot(t)
	for _, layerCount := range []int{1, 2} {
		t.Run(fmt.Sprintf("layers-%d", layerCount), func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			sn, err := NewSnapshotter(ctx, root, &dummyFs{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if sn != nil {
					sn.Close()
				}
			}()
			var parent string
			var lowerPaths []string
			for i := 0; i < layerCount; i++ {
				key := fmt.Sprintf("base-%d", i)
				mounts, err := sn.Prepare(ctx, key, parent)
				if err != nil {
					t.Fatal(err)
				}
				_ = mounts // Populate the upperdir directly, just as unpack does.
				upper := filepath.Join(getBasePath(ctx, sn, root, key), "fs")
				if err := os.WriteFile(filepath.Join(upper, key), []byte("image contents"), 0644); err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					if err := os.WriteFile(filepath.Join(upper, "nonroot"), []byte("nonroot contents"), 0640); err != nil {
						t.Fatal(err)
					}
					if err := os.Chown(filepath.Join(upper, "nonroot"), 123, 456); err != nil {
						t.Fatal(err)
					}
					if err := os.Link(filepath.Join(upper, key), filepath.Join(upper, "hardlink")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(key, filepath.Join(upper, "symlink")); err != nil {
						t.Fatal(err)
					}
				}
				lowerPaths = append(lowerPaths, upper)
				parent = "committed-" + key
				if err := sn.Commit(ctx, parent, key); err != nil {
					t.Fatal(err)
				}
			}

			for _, shift := range []uint32{100000, 200000} {
				key := fmt.Sprintf("container-%d", shift)
				labels := map[string]string{
					snapshots.LabelSnapshotUIDMapping: fmt.Sprintf("0:%d:65536", shift),
					snapshots.LabelSnapshotGIDMapping: fmt.Sprintf("0:%d:65536", shift),
				}
				mounts, err := sn.Prepare(ctx, key, parent, snapshots.WithLabels(labels))
				if err != nil {
					t.Fatal(err)
				}
				dir := getBasePath(ctx, sn, root, key)
				mapping, err := sn.(*snapshotter).readLocalIDMap(filepath.Base(dir))
				if err != nil {
					t.Fatal(err)
				}
				if mapping == nil {
					if os.Getenv("SOCI_REQUIRE_LOCAL_IDMAP") == "1" {
						t.Fatal("kernel idmapped mounts required, but recursive chown was used")
					}
					t.Skip("host does not support kernel idmapped mounts")
				}
				upper := filepath.Join(dir, "fs")
				entries, err := os.ReadDir(upper)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Fatalf("create copied image files into upper: %v", entries)
				}

				// A client editing the request must not change an existing mount.
				_, err = sn.Update(ctx, snapshots.Info{Name: key, Labels: map[string]string{
					snapshots.LabelSnapshotUIDMapping: "0:300000:65536",
					snapshots.LabelSnapshotGIDMapping: "0:400000:65536",
				}}, "labels."+snapshots.LabelSnapshotUIDMapping, "labels."+snapshots.LabelSnapshotGIDMapping)
				if err != nil {
					t.Fatal(err)
				}

				// Recover from persistent metadata, not an in-memory ID map.
				if err := sn.Close(); err != nil {
					t.Fatal(err)
				}
				sn = nil
				sn, err = NewSnapshotter(ctx, root, &dummyFs{})
				if err != nil {
					t.Fatal(err)
				}
				recovered, err := sn.Mounts(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(mounts, recovered) {
					t.Fatalf("mounts changed after restart: %v != %v", mounts, recovered)
				}
				if err := mount.WithTempMount(ctx, recovered, func(path string) error {
					assertOwner(t, filepath.Join(path, "base-0"), shift, shift)
					assertOwner(t, filepath.Join(path, "nonroot"), shift+123, shift+456)
					assertOwner(t, filepath.Join(path, "hardlink"), shift, shift)
					assertOwner(t, filepath.Join(path, "symlink"), shift, shift)
					// Writing a lower file must copy up while retaining mapped ownership.
					return os.WriteFile(filepath.Join(path, "base-0"), []byte("container write"), 0644)
				}); err != nil {
					t.Fatal(err)
				}
				assertOwner(t, filepath.Join(upper, "base-0"), shift, shift)
				for _, lower := range lowerPaths {
					for i := 0; i < layerCount; i++ {
						file := filepath.Join(lower, fmt.Sprintf("base-%d", i))
						if _, err := os.Stat(file); os.IsNotExist(err) {
							continue
						}
						assertOwner(t, file, 0, 0)
						data, err := os.ReadFile(file)
						if err != nil || strings.TrimSpace(string(data)) != "image contents" {
							t.Fatalf("shared image changed: %q, %v", data, err)
						}
					}
				}
			}
		})
	}
}

func TestLocalIDMapFallback(t *testing.T) {
	testutil.RequiresRoot(t)
	for _, tc := range []struct {
		name       string
		mountError error
		wantError  bool
	}{
		{name: "unsupported", mountError: syscall.EOPNOTSUPP},
		{name: "io-error", mountError: syscall.EIO, wantError: true},
		{name: "cancellation", mountError: context.Canceled, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, hook := logtest.NewNullLogger()
			ctx := log.WithLogger(context.Background(), logrus.NewEntry(logger))
			root := t.TempDir()
			sn, err := NewSnapshotter(ctx, root, &dummyFs{})
			if err != nil {
				t.Fatal(err)
			}
			defer sn.Close()
			if _, err := sn.Prepare(ctx, "unpack", ""); err != nil {
				t.Fatal(err)
			}
			lower := filepath.Join(getBasePath(ctx, sn, root, "unpack"), "fs")
			if err := os.WriteFile(filepath.Join(lower, "file"), []byte("image"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := sn.Commit(ctx, "base", "unpack"); err != nil {
				t.Fatal(err)
			}
			sn.(*snapshotter).localIDMapMount = func(context.Context, []mount.Mount) error {
				return fmt.Errorf("test probe: %w", tc.mountError)
			}
			_, err = sn.Prepare(ctx, "container", "base", snapshots.WithLabels(map[string]string{
				snapshots.LabelSnapshotUIDMapping: "0:100000:65536",
				snapshots.LabelSnapshotGIDMapping: "0:100000:65536",
			}))
			if (err != nil) != tc.wantError {
				t.Fatalf("Prepare error = %v, wantError = %v", err, tc.wantError)
			}
			dir := getBasePath(ctx, sn, root, "container")
			upper := filepath.Join(dir, "fs")
			mapping, err := sn.(*snapshotter).readLocalIDMap(filepath.Base(dir))
			if err != nil {
				t.Fatal(err)
			}
			if mapping != nil {
				t.Fatal("failed probe persisted fast-path state")
			}
			warned := false
			for _, entry := range hook.AllEntries() {
				if entry.Level == logrus.WarnLevel && strings.Contains(entry.Message, "falling back to recursive rootfs chown") {
					warned = true
				}
			}
			if tc.wantError {
				assertOwner(t, upper, 0, 0)
				entries, err := os.ReadDir(upper)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Fatal("fatal probe failure triggered copy-up")
				}
				if warned {
					t.Fatal("fatal failure logged recursive fallback")
				}
			} else {
				// The upperdir must be shifted exactly once after the probe's
				// temporary ownership change has been rolled back.
				assertOwner(t, upper, 100000, 100000)
				assertOwner(t, filepath.Join(upper, "file"), 100000, 100000)
				if !warned {
					t.Fatal("recursive chown did not emit a warning")
				}
			}
			assertOwner(t, filepath.Join(lower, "file"), 0, 0)
		})
	}
}

// Run with -test.root -bench BenchmarkLocalIDMapPrepare -benchtime=3x.
// Both arms share the same image layout; only the mount probe is forced to
// report unsupported in the recursive-chown arm.
func BenchmarkLocalIDMapPrepare(b *testing.B) {
	testutil.RequiresRoot(b)
	for _, fast := range []bool{true, false} {
		name := "recursive-chown"
		if fast {
			name = "kernel-idmap"
		}
		b.Run(name, func(b *testing.B) {
			ctx := context.Background()
			root := b.TempDir()
			sn, err := NewSnapshotter(ctx, root, &dummyFs{})
			if err != nil {
				b.Fatal(err)
			}
			defer sn.Close()
			if _, err := sn.Prepare(ctx, "unpack", ""); err != nil {
				b.Fatal(err)
			}
			lower := filepath.Join(getBasePath(ctx, sn, root, "unpack"), "fs")
			data := bytes.Repeat([]byte("x"), 4096)
			for i := 0; i < 10000; i++ {
				if err := os.WriteFile(filepath.Join(lower, fmt.Sprintf("file-%05d", i)), data, 0644); err != nil {
					b.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(lower, "large-file"), bytes.Repeat([]byte("x"), 64*1024*1024), 0644); err != nil {
				b.Fatal(err)
			}
			if err := sn.Commit(ctx, "base", "unpack"); err != nil {
				b.Fatal(err)
			}
			if !fast {
				sn.(*snapshotter).localIDMapMount = func(context.Context, []mount.Mount) error { return syscall.EOPNOTSUPP }
			}
			labels := map[string]string{
				snapshots.LabelSnapshotUIDMapping: "0:100000:65536",
				snapshots.LabelSnapshotGIDMapping: "0:100000:65536",
			}
			var allocated int64
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				key := fmt.Sprintf("container-%d", i)
				if _, err := sn.Prepare(ctx, key, "base", snapshots.WithLabels(labels)); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				dir := getBasePath(ctx, sn, root, key)
				mapping, err := sn.(*snapshotter).readLocalIDMap(filepath.Base(dir))
				if err != nil {
					b.Fatal(err)
				}
				mapped := mapping != nil
				if mapped != fast {
					b.Fatalf("kernel-idmap=%v, want %v", mapped, fast)
				}
				usage, err := fs.DiskUsage(ctx, filepath.Join(dir, "fs"))
				if err != nil {
					b.Fatal(err)
				}
				allocated += usage.Size
				if err := sn.Remove(ctx, key); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
			b.StopTimer()
			b.ReportMetric(float64(allocated)/float64(b.N), "upper-bytes/op")
		})
	}
}

func assertOwner(t *testing.T, path string, uid, gid uint32) {
	t.Helper()
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat := st.Sys().(*syscall.Stat_t)
	if stat.Uid != uid || stat.Gid != gid {
		t.Fatalf("%s owner = %d:%d, want %d:%d", path, stat.Uid, stat.Gid, uid, gid)
	}
}
