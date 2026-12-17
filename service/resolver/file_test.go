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

package resolver

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/awslabs/soci-snapshotter/config"
	"github.com/awslabs/soci-snapshotter/service/keychain/file"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/pkg/reference"
	"github.com/stretchr/testify/require"
)

func publishRecord(t *testing.T, dir, repo, secret string) {
	t.Helper()
	data, err := json.Marshal(file.Credential{Version: 1, Repository: repo, Username: "user", Password: secret, ExpiresAt: time.Now().Add(time.Hour)})
	require.NoError(t, err)
	tmp := filepath.Join(dir, "pending")
	require.NoError(t, os.WriteFile(tmp, data, 0600))
	require.NoError(t, os.Rename(tmp, filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(repo))))))
}

// Keep the same range client across rotation, as a mounted layer does. A
// different scope forces containerd to exchange the cached secret again.
func TestFileKeychainRotation(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		newScope, samePassword, failFirst bool
	}{
		{name: "registry rejects cached bearer"},
		{name: "token endpoint rejects stale password", newScope: true},
		{name: "revoked bearer with unchanged password", samePassword: true},
		{name: "transient token failure with unchanged password", samePassword: true, failFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rotated atomic.Bool
			var rejected, exchanges atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				want := "first"
				if rotated.Load() {
					want = "second"
				}
				if r.URL.Path == "/token" {
					if exchanges.Add(1) == 1 && tc.failFirst {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					password := want
					if tc.samePassword {
						password = "first"
					}
					if r.FormValue("password") != password {
						rejected.Add(1)
						w.WriteHeader(http.StatusForbidden)
						return
					}
					fmt.Fprintf(w, `{"access_token":%q,"expires_in":300}`, want)
					return
				}
				if r.Header.Get("Authorization") != "Bearer "+want {
					w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+r.Host+`/token",service="registry",scope="repository:team/model:pull"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.Header.Get("Range") != "bytes=0-3" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusPartialContent)
			}))
			defer server.Close()
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, 0700))
			ref, err := reference.Parse(server.Listener.Addr().String() + "/team/model:latest")
			require.NoError(t, err)
			publishRecord(t, dir, ref.Locator, "first")
			rm := NewRegistryManager(t.Context(), config.RetryableHTTPClientConfig{}, config.ResolverConfig{EnableAuthClientSharing: true}, nil)
			rm.fileDirectory = dir
			rm.retryClient.HTTPClient = server.Client()
			hosts, err := rm.AsRegistryHosts()(ref)
			require.NoError(t, err)
			client := hosts[0].Client
			fetch := func(scope string) error {
				req, err := http.NewRequestWithContext(docker.WithScope(t.Context(), scope), http.MethodGet, server.URL+"/v2/team/model/blobs/test", nil)
				if err != nil {
					return err
				}
				req.Header.Set("Range", "bytes=0-3")
				resp, err := client.Do(req)
				if err != nil {
					return err
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusPartialContent {
					return fmt.Errorf("range status %d", resp.StatusCode)
				}
				return nil
			}
			scope := "repository:team/model:pull"
			if tc.failFirst {
				require.Error(t, fetch(scope))
			} else {
				require.NoError(t, fetch(scope))
				if !tc.samePassword {
					publishRecord(t, dir, ref.Locator, "second")
				}
				rotated.Store(true)
			}
			if tc.newScope {
				scope = "repository:team/model:pull,push"
			}
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					if err := fetch(scope); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if tc.newScope {
				require.Positive(t, rejected.Load())
			} else {
				require.Equal(t, int32(2), exchanges.Load())
			}
		})
	}
}

func TestManagedRegistryIsolation(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	cfg := config.FileKeychainConfig{Directory: dir, Registries: []string{"registry.example.com"}}
	calls := 0
	fallback := func(reference.Spec) ([]docker.RegistryHost, error) { calls++; return nil, nil }
	hosts, err := WithFileKeychain(t.Context(), fallback, cfg, config.RetryableHTTPClientConfig{}, config.ResolverConfig{EnableAuthClientSharing: true})
	require.NoError(t, err)
	_, err = hosts(reference.Spec{Locator: "other.example.com/app"})
	require.NoError(t, err)
	ref := reference.Spec{Locator: "registry.example.com/app"}
	a, err := hosts(ref)
	require.NoError(t, err)
	b, err := hosts(reference.Spec{Locator: "registry.example.com/other"})
	require.NoError(t, err)
	require.NotSame(t, a[0].Client, b[0].Client)
	_, err = a[0].Client.Get("https://registry.example.com/v2/")
	require.Error(t, err)
	require.Equal(t, 1, calls)
	h := &fileAuthHandler{ref: ref, directory: dir}
	req := httptest.NewRequest(http.MethodGet, "https://registry.example.com/v2/", nil)
	resp := &http.Response{Request: req, Header: make(http.Header)}
	resp.Header.Set("WWW-Authenticate", `Bearer realm="https://other.example.com/token"`)
	require.ErrorContains(t, h.HandleChallenge(t.Context(), resp), "token origin")
	req.URL.Host = "other.example.com"
	req.Header.Set("Authorization", "test")
	_, err = h.AuthorizeRequest(t.Context(), req)
	require.NoError(t, err)
	require.Empty(t, req.Header.Get("Authorization"))
	require.ErrorContains(t, h.HandleChallenge(t.Context(), resp), "challenge origin")
}
