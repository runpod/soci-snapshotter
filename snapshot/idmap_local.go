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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"

	"github.com/awslabs/soci-snapshotter/idtools"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	"github.com/containerd/log"
	"github.com/opencontainers/runtime-spec/specs-go"
)

// Persist the selected mechanism and mapping: Mounts must return the same mount
// after a snapshotter restart, without chowning a second time. Older snapshots
// without this label retain their already-shifted filesystem representation.
const localIDMapLabel = "containerd.io/snapshot/soci.local-idmap"

func mappingString(entries []specs.LinuxIDMapping) string {
	parts := make([]string, len(entries))
	for i, entry := range entries {
		parts[i] = fmt.Sprintf("%d:%d:%d", entry.ContainerID, entry.HostID, entry.Size)
	}
	return strings.Join(parts, ",")
}

func localIDMapOptions(labels map[string]string) ([]string, error) {
	encoded, ok := labels[localIDMapLabel]
	if !ok {
		return nil, nil
	}
	var mapping idtools.IDMap
	if err := json.Unmarshal([]byte(encoded), &mapping); err != nil {
		return nil, fmt.Errorf("invalid local idmap state: %w", err)
	}
	if len(mapping.UidMap) == 0 || len(mapping.GidMap) == 0 {
		return nil, fmt.Errorf("local idmapped mounts require both UID and GID mappings")
	}
	return []string{"uidmap=" + mappingString(mapping.UidMap), "gidmap=" + mappingString(mapping.GidMap)}, nil
}

// setupLocalIDMap uses containerd's mount implementation, just like the native
// overlayfs snapshotter. Containerd idmaps the lowerdirs, not the writable upper.
// Probe the actual mount on this snapshot's backing filesystem before selecting
// it, so unsupported kernels/filesystems can still use the slow chown fallback.
func (o *snapshotter) setupLocalIDMap(ctx context.Context, s storage.Snapshot, key, parent string, mapping idtools.IDMap) (bool, error) {
	if len(s.ParentIDs) == 0 {
		return false, nil
	}
	// An absent index on the immediate parent alone does not prove that every
	// ancestor is a normal local directory. Do not kernel-idmap FUSE mounts.
	for ancestor := parent; ancestor != ""; {
		info, err := o.Stat(ctx, ancestor)
		if err != nil {
			return false, err
		}
		if _, remote := info.Labels[remoteLabel]; remote {
			return false, nil
		}
		ancestor = info.Parent
	}
	encoded, err := json.Marshal(mapping)
	if err != nil {
		return false, err
	}
	mapOptions, err := localIDMapOptions(map[string]string{localIDMapLabel: string(encoded)})
	if err != nil {
		return false, err
	}
	mounts, err := o.mounts(ctx, s, key, parent)
	if err != nil {
		return false, err
	}
	for i := range mounts {
		mounts[i].Options = append(mounts[i].Options, mapOptions...)
	}

	// Only this new directory needs its ownership changed. Leave the shared
	// image inodes untouched. Save its original owner before trying the mount,
	// since recursive fallback must not shift this directory twice.
	upper := o.upperPath(s.ID)
	st, err := os.Stat(upper)
	if err != nil {
		return false, err
	}
	original := st.Sys().(*syscall.Stat_t)
	root, err := mapping.ToHost(idtools.User{Uid: 0, Gid: 0})
	if err != nil {
		return false, err
	}
	if err := os.Lchown(upper, int(root.Uid), int(root.Gid)); err != nil {
		return false, err
	}
	if err := o.localIDMapMount(ctx, mounts); err != nil {
		if restoreErr := os.Lchown(upper, int(original.Uid), int(original.Gid)); restoreErr != nil {
			return false, fmt.Errorf("restore upperdir after idmap mount failure (%v): %w", err, restoreErr)
		}
		// Do not disguise I/O, metadata, or cancellation errors as lack of
		// kernel support. These must fail creation, not start rewriting files.
		if !idmapUnsupported(err) {
			return false, fmt.Errorf("probe local idmapped mount: %w", err)
		}
		log.G(ctx).WithError(err).WithField("snapshot", key).Debug("local idmapped mount is not supported")
		return false, nil
	}
	if _, err := o.Update(ctx, snapshots.Info{Name: key, Labels: map[string]string{localIDMapLabel: string(encoded)}}, "labels."+localIDMapLabel); err != nil {
		return false, err
	}
	log.G(ctx).WithField("snapshot", key).Info("using kernel idmapped mounts for local layers without a SOCI index")
	return true, nil
}

func idmapUnsupported(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EPERM)
}
