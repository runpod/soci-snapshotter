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

// Package file reads atomically published, repository-scoped registry credentials.
package file

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Credential is the v1 record. Repository is the canonical registry/path without tag or digest.
type Credential struct {
	Version    int       `json:"version"`
	Repository string    `json:"repository"`
	Username   string    `json:"username"`
	Password   string    `json:"password"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

func Read(directory, repository string) (Credential, error) {
	// Check the opened objects, not paths a concurrent rotation could replace.
	d, err := unix.Open(directory, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return Credential{}, err
	}
	defer unix.Close(d)
	var st unix.Stat_t
	if err := unix.Fstat(d, &st); err != nil {
		return Credential{}, err
	}
	if int(st.Uid) != os.Geteuid() || st.Mode&07777 != 0700 {
		return Credential{}, errors.New("unsafe credential directory")
	}
	name := fmt.Sprintf("%x.json", sha256.Sum256([]byte(repository)))
	fd, err := unix.Openat(d, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return Credential{}, err
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	if err := unix.Fstat(fd, &st); err != nil {
		return Credential{}, err
	}
	if int(st.Uid) != os.Geteuid() || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&07777 != 0600 || st.Nlink != 1 {
		return Credential{}, errors.New("unsafe registry credential file")
	}
	const maxSize = 64 << 10
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return Credential{}, err
	}
	var c Credential
	if len(data) > maxSize || json.Unmarshal(data, &c) != nil || c.Version != 1 || c.Repository != repository || strings.TrimSpace(c.Username) == "" || strings.Contains(c.Username, ":") || strings.TrimSpace(c.Password) == "" || !time.Now().Before(c.ExpiresAt) {
		return Credential{}, errors.New("invalid or expired registry credential")
	}
	return c, nil
}
