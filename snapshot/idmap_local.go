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
	"path/filepath"
	"syscall"

	"github.com/awslabs/soci-snapshotter/idtools"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	"github.com/containerd/continuity"
	"github.com/containerd/log"
)

// Store the mappings that passed the probe outside fs/ and client-writable labels.
type localIDMap struct {
	UIDMap string `json:"uidmap"`
	GIDMap string `json:"gidmap"`
}

func (m localIDMap) mountOptions() []string {
	return []string{"uidmap=" + m.UIDMap, "gidmap=" + m.GIDMap}
}

func (o *snapshotter) localIDMapPath(id string) string {
	return filepath.Join(o.root, "snapshots", id, "idmap.json")
}

func (o *snapshotter) writeLocalIDMap(id string, mapping localIDMap) error {
	data, err := json.Marshal(mapping)
	if err != nil {
		return err
	}
	return continuity.AtomicWriteFile(o.localIDMapPath(id), data, 0600)
}

func (o *snapshotter) readLocalIDMap(id string) (*localIDMap, error) {
	data, err := os.ReadFile(o.localIDMapPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var mapping localIDMap
	if err := json.Unmarshal(data, &mapping); err != nil {
		return nil, err
	}
	if mapping.UIDMap == "" || mapping.GIDMap == "" {
		return nil, errors.New("incomplete local idmap metadata")
	}
	var parsed idtools.IDMap
	if err := parsed.Unmarshal(mapping.UIDMap, mapping.GIDMap); err != nil {
		return nil, err
	}
	return &mapping, nil
}

// setupLocalIDMap uses containerd's mount implementation, just like the native
// overlayfs snapshotter. Containerd idmaps the lowerdirs, not the writable upper.
// Briefly mount and unmount this snapshot to check whether the kernel and
// filesystem support ID mapping. If they don't, use recursive chown instead.
func (o *snapshotter) setupLocalIDMap(ctx context.Context, s storage.Snapshot, key, parent string, mapping idtools.IDMap, labels map[string]string) (bool, string, error) {
	if len(s.ParentIDs) == 0 {
		return false, "snapshot has no parent layers", nil
	}
	// Skip kernel ID mapping if any parent layer is a SOCI remote FUSE mount.
	for ancestor := parent; ancestor != ""; {
		info, err := o.Stat(ctx, ancestor)
		if err != nil {
			return false, "", err
		}
		if _, remote := info.Labels[remoteLabel]; remote {
			return false, "ancestor is a remote SOCI layer", nil
		}
		ancestor = info.Parent
	}
	requested := localIDMap{
		UIDMap: labels[snapshots.LabelSnapshotUIDMapping],
		GIDMap: labels[snapshots.LabelSnapshotGIDMapping],
	}
	if requested.UIDMap == "" || requested.GIDMap == "" {
		return false, "", errors.New("local idmapped mounts require both UID and GID mappings")
	}
	mounts, err := o.mounts(ctx, s, parent)
	if err != nil {
		return false, "", err
	}
	for i := range mounts {
		mounts[i].Options = append(mounts[i].Options, requested.mountOptions()...)
	}

	// Only this new directory needs its ownership changed. Leave the shared
	// image inodes untouched. Save its original owner before trying the mount,
	// since recursive fallback must not shift this directory twice.
	upper := o.upperPath(s.ID)
	st, err := os.Stat(upper)
	if err != nil {
		return false, "", err
	}
	original := st.Sys().(*syscall.Stat_t)
	root, err := mapping.ToHost(idtools.User{Uid: 0, Gid: 0})
	if err != nil {
		return false, "", err
	}
	if err := os.Lchown(upper, int(root.Uid), int(root.Gid)); err != nil {
		return false, "", err
	}
	if err := o.localIDMapMount(ctx, mounts); err != nil {
		if restoreErr := os.Lchown(upper, int(original.Uid), int(original.Gid)); restoreErr != nil {
			return false, "", fmt.Errorf("restore upperdir after idmap mount failure (%v): %w", err, restoreErr)
		}
		// Do not disguise I/O, metadata, or cancellation errors as lack of
		// kernel support. These must fail creation, not start rewriting files.
		if !idmapUnsupported(err) {
			return false, "", fmt.Errorf("temporarily mount snapshot with ID mapping: %w", err)
		}
		return false, fmt.Sprintf("local idmapped mount probe failed: %v", err), nil
	}
	if err := o.writeLocalIDMap(s.ID, requested); err != nil {
		return false, "", fmt.Errorf("persist local idmap for snapshot %s: %w", s.ID, err)
	}
	log.G(ctx).WithField("snapshot", key).Info("using kernel idmapped mounts for local layers without a SOCI index")
	return true, "", nil
}

func idmapUnsupported(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EPERM)
}
