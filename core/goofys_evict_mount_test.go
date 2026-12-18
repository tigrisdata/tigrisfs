// Copyright 2026 Tigris Data, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build linux

package core

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tigrisdata/tigrisfs/core/cfg"
)

const heldDirFiles = 20

func heldDirKeys() []string {
	keys := []string{"a/", "a/b/"}
	for i := 0; i < heldDirFiles; i++ {
		keys = append(keys, fmt.Sprintf("a/b/file%02d", i))
	}
	sort.Strings(keys)
	return keys
}

func listKeys(keys []string, param *ListBlobsInput) *ListBlobsOutput {
	prefix := NilStr(param.Prefix)
	delimiter := NilStr(param.Delimiter)
	after := NilStr(param.StartAfter)
	if param.ContinuationToken != nil {
		after = *param.ContinuationToken
	}
	now := time.Now()
	out := &ListBlobsOutput{}
	seenPrefixes := map[string]bool{}
	for _, key := range keys {
		if !strings.HasPrefix(key, prefix) || key <= after {
			continue
		}
		rest := key[len(prefix):]
		if i := strings.Index(rest, delimiter); delimiter != "" && i >= 0 {
			common := prefix + rest[:i+len(delimiter)]
			if !seenPrefixes[common] {
				seenPrefixes[common] = true
				out.Prefixes = append(out.Prefixes, BlobPrefixOutput{Prefix: PString(common)})
			}
			continue
		}
		out.Items = append(out.Items, BlobItemOutput{
			Key:          PString(key),
			ETag:         PString("\"etag\""),
			LastModified: &now,
			StorageClass: PString("STANDARD"),
		})
	}
	return out
}

func headKey(keys []string, param *HeadBlobInput) (*HeadBlobOutput, error) {
	i := sort.SearchStrings(keys, param.Key)
	if i == len(keys) || keys[i] != param.Key {
		return nil, syscall.ENOENT
	}
	now := time.Now()
	return &HeadBlobOutput{
		BlobItemOutput: BlobItemOutput{Key: PString(param.Key), ETag: PString("\"etag\""), LastModified: &now},
		IsDirBlob:      strings.HasSuffix(param.Key, "/"),
	}, nil
}

func mountHeldDirFs(t *testing.T, mountPoint string) *Goofys {
	keys := heldDirKeys()
	backend := &TestBackend{
		err:          syscall.ENOSYS,
		capabilities: &Capabilities{Name: "s3", MaxMultipartSize: 5 * 1024 * 1024 * 1024},
		ListBlobsFunc: func(param *ListBlobsInput) (*ListBlobsOutput, error) {
			return listKeys(keys, param), nil
		},
		HeadBlobFunc: func(param *HeadBlobInput) (*HeadBlobOutput, error) {
			return headKey(keys, param)
		},
	}
	flags := cfg.DefaultFlags()
	flags.StatCacheTTL = time.Second
	flags.EntryLimit = 1
	flags.MountPoint = mountPoint
	fs, err := newGoofys(context.Background(), "test", flags, func(string, *cfg.FlagStorage) (StorageBackend, error) {
		return backend, nil
	})
	require.NoError(t, err)
	mfs, err := mountFuseFS(fs)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mfs.Unmount()) })
	return fs
}

type dirHolder struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
}

func startDirHolder(t *testing.T, dir string) *dirHolder {
	cmd := exec.Command("/bin/sh", "-c", "ls -l . >/dev/null && echo ready && read go && ls . | wc -l && /bin/pwd -P")
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	holder := &dirHolder{cmd: cmd, stdin: stdin, stdout: bufio.NewReader(stdout)}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	line, err := holder.stdout.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready\n", line)
	return holder
}

func (h *dirHolder) useDir(t *testing.T) string {
	_, err := h.stdin.Write([]byte("go\n"))
	require.NoError(t, err)
	out, err := io.ReadAll(h.stdout)
	require.NoError(t, err)
	require.NoError(t, h.cmd.Wait())
	return string(out)
}

func trackedInodes(fs *Goofys) int {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	return len(fs.inodes)
}

func TestEvictorKeepsWorkingDirectoryUsable(t *testing.T) {
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("needs /dev/fuse")
	}
	mountPoint, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	fs := mountHeldDirFs(t, mountPoint)
	held := filepath.Join(mountPoint, "a", "b")

	holder := startDirHolder(t, held)
	require.Greater(t, trackedInodes(fs), heldDirFiles)

	rootAndHeldPath := 3
	require.Eventually(t, func() bool {
		return trackedInodes(fs) <= rootAndHeldPath
	}, 30*time.Second, 50*time.Millisecond)

	require.Equal(t, fmt.Sprintf("%d\n%s\n", heldDirFiles, held), holder.useDir(t))
}
