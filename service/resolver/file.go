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
	"context"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/awslabs/soci-snapshotter/config"
	"github.com/awslabs/soci-snapshotter/service/keychain/file"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/containerd/containerd/v2/core/remotes/docker/auth"
	"github.com/containerd/containerd/v2/pkg/reference"
	"golang.org/x/sync/semaphore"
)

// WithFileKeychain routes managed registries exclusively through the file provider.
// Other registries keep their existing Docker, CRI or Kubernetes configuration.
func WithFileKeychain(ctx context.Context, fallback RegistryHosts, cfg config.FileKeychainConfig, httpCfg config.RetryableHTTPClientConfig, registryCfg config.ResolverConfig) (RegistryHosts, error) {
	if !filepath.IsAbs(cfg.Directory) || len(cfg.Registries) == 0 {
		return nil, errors.New("file keychain requires an absolute directory and registry hosts")
	}
	for _, host := range cfg.Registries {
		u, err := url.Parse("https://" + host)
		canonical, hostErr := docker.DefaultHost(host)
		if err != nil || u.Hostname() == "" || u.Host != host || hostErr != nil || canonical != host || DefaultScheme(host) != "https" || len(registryCfg.Host[host].Mirrors) > 0 {
			return nil, errors.New("file keychain requires direct HTTPS registry hosts without mirrors")
		}
	}
	rm := NewRegistryManager(ctx, httpCfg, registryCfg, nil)
	rm.fileDirectory = cfg.Directory
	// Never forward credentials to a redirect target (including subdomains),
	// or replay a token exchange POST to a different origin.
	rm.retryClient.HTTPClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || req.URL.Scheme != "https" || req.URL.User != nil {
			return errors.New("invalid registry redirect")
		}
		if req.URL.Host != via[0].URL.Host {
			if req.Method != http.MethodGet && req.Method != http.MethodHead {
				return errors.New("cross-host token redirect")
			}
			req.Header.Del("Authorization")
		}
		return nil
	}
	managed := rm.AsRegistryHosts()
	return func(ref reference.Spec) ([]docker.RegistryHost, error) {
		if slices.Contains(cfg.Registries, ref.Hostname()) {
			return managed(ref)
		}
		return fallback(ref)
	}, nil
}

// Mounted fetchers retain their auth handler across registry-manager cache
// eviction. Replace the Docker authorizer here: it caches the original secret
// even when fetching a new bearer token. Serialize token operations per image:
// containerd v2.2.9 reads token expiry before a concurrent exchange publishes it.
// Waiters can cancel, and blob requests run outside this gate.
type fileAuthHandler struct {
	directory  string
	ref        reference.Spec
	client     *http.Client
	header     http.Header
	gate       *semaphore.Weighted
	credential file.Credential
	recheck    time.Time
	current    docker.Authorizer
	generation uint64
}

type fileAuthGenerationKey struct{}

func (rm *RegistryManager) newFileAuthHandler(ref reference.Spec) *fileAuthHandler {
	return &fileAuthHandler{directory: rm.fileDirectory, ref: ref, client: rm.retryClient.StandardClient(), header: rm.header, gate: semaphore.NewWeighted(1)}
}

func (h *fileAuthHandler) authorizer(force bool) (docker.Authorizer, error) {
	// Caller holds gate.
	now := time.Now()
	if !force && h.current != nil && now.Before(h.recheck) && now.Before(h.credential.ExpiresAt) {
		return h.current, nil
	}
	c, err := file.Read(h.directory, h.ref.Locator)
	if err != nil {
		h.recheck = time.Time{}
		return nil, err
	}
	if h.current == nil || c != h.credential {
		h.generation++
		h.credential = c
		h.current = docker.NewDockerAuthorizer(docker.WithAuthClient(h.client), docker.WithAuthHeader(h.header), docker.WithAuthCreds(func(host string) (string, string, error) {
			if host != h.ref.Hostname() {
				return "", "", errors.New("unexpected credential host")
			}
			return c.Username, c.Password, nil
		}))
	}
	h.recheck = now.Add(30 * time.Second)
	return h.current, nil
}

func (h *fileAuthHandler) AuthorizeRequest(ctx context.Context, req *http.Request) (*http.Request, error) {
	req.Header.Del("Authorization")
	if req.URL.Host != h.ref.Hostname() {
		return req, nil // signed blob URL
	}
	if req.URL.Scheme != "https" {
		return nil, errors.New("file credentials require HTTPS")
	}
	if err := h.gate.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer h.gate.Release(1)
	a, err := h.authorizer(false)
	if err != nil {
		return nil, err
	}
	if err = a.Authorize(ctx, req); err != nil {
		// Containerd also caches failed exchanges (including cancellation).
		// Drop that cache even if the file hasn't changed.
		h.current = nil
		if ctx.Err() != nil {
			return nil, err
		}
		previous := h.credential
		_, readErr := h.authorizer(true)
		if readErr != nil {
			return nil, readErr
		}
		if h.credential == previous {
			return nil, err
		}
		// With new credentials, start the normal registry challenge flow.
		return req, nil
	}
	if strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ") {
		req = req.WithContext(context.WithValue(req.Context(), fileAuthGenerationKey{}, h.generation))
	}
	return req, nil
}

func (h *fileAuthHandler) HandleChallenge(ctx context.Context, resp *http.Response) error {
	u := resp.Request.URL
	if u.Scheme != "https" || u.Host != h.ref.Hostname() {
		return errors.New("unexpected registry challenge origin")
	}
	for _, c := range auth.ParseAuthHeader(resp.Header) {
		if c.Scheme == auth.BearerAuth {
			realm, err := url.Parse(c.Parameters["realm"])
			if err != nil || realm.Scheme != "https" || realm.Host != u.Host || realm.User != nil {
				return errors.New("unexpected registry token origin")
			}
		}
	}
	if err := h.gate.Acquire(ctx, 1); err != nil {
		return err
	}
	defer h.gate.Release(1)
	// A plain 401 can reject a bearer without an invalid_token parameter.
	// Don't let late responses evict a newer token fetched by another reader.
	if sent, ok := resp.Request.Context().Value(fileAuthGenerationKey{}).(uint64); ok {
		if sent != h.generation {
			return nil
		}
		h.current = nil
	}
	a, err := h.authorizer(true)
	if err != nil {
		return err
	}
	return a.AddResponses(ctx, []*http.Response{resp})
}
