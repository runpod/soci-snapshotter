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

package file

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRead(t *testing.T) {
	const repo = "registry.example.com/acme/app"
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	path := filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(repo))))
	for _, tc := range []struct {
		name, repository string
		ttl              time.Duration
		mode             os.FileMode
		valid            bool
	}{
		{"valid", repo, time.Hour, 0600, true},
		{"wrong repository", repo + "-other", time.Hour, 0600, false},
		{"expired", repo, -time.Minute, 0600, false},
		{"group readable", repo, time.Hour, 0640, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := Credential{1, tc.repository, "user", "test-only", time.Now().UTC().Add(tc.ttl)}
			data, err := json.Marshal(record)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0600))
			require.NoError(t, os.Chmod(path, tc.mode))
			got, err := Read(dir, repo)
			if tc.valid {
				require.NoError(t, err)
				require.Equal(t, record, got)
			} else {
				require.Error(t, err)
				require.Zero(t, got)
			}
		})
	}
}
