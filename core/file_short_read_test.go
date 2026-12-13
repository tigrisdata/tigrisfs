// Copyright 2026 Yandex LLC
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

package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jacobsa/fuse/fuseops"

	"github.com/tigrisdata/tigrisfs/core/cfg"
)

const shortReadObjectSize = 600

func newShortReadTestInode(t *testing.T) (*Inode, *int32) {
	t.Helper()
	s3 := &fakeObjectS3{
		objects: map[string][]byte{"/testbucket/file": make([]byte, shortReadObjectSize)},
		uploads: map[string]map[int]fakeS3Part{},
	}
	var rangedReads int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.Header.Get("Range") != "" {
			atomic.AddInt32(&rangedReads, 1)
		}
		s3.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	flags := cfg.DefaultFlags()
	flags.Endpoint = server.URL
	flags.ReadRetryInterval = time.Millisecond
	flags.ReadRetryMax = time.Millisecond
	flags.ReadRetryAttempts = 4
	config := (&cfg.S3Config{
		Region: "us-east-1", RegionSet: true, AccessKey: "test", SecretKey: "test",
		NoDetect: true, NoExpireMultipart: true,
	}).Init()
	flags.Backend = config
	fs, err := newGoofys(context.Background(), "testbucket", flags,
		func(bucket string, flags *cfg.FlagStorage) (StorageBackend, error) {
			return NewS3(bucket, flags, config)
		})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fs.Shutdown)

	inode := NewInode(fs, fs.getInodeOrDie(fuseops.RootInodeID), "file")
	inode.readCond = sync.NewCond(&inode.mu)
	return inode, &rangedReads
}

func readFromServer(inode *Inode, size uint64) error {
	cloud, key := inode.cloud()
	inode.retryRead(cloud, key, 0, size, true)
	inode.mu.Lock()
	defer inode.mu.Unlock()
	return inode.readError
}

func TestReadPastObjectEndIsNotRetried(t *testing.T) {
	inode, rangedReads := newShortReadTestInode(t)

	err := readFromServer(inode, 2*shortReadObjectSize)

	if err != syscall.ERANGE {
		t.Fatalf("read past the end of the object returned %v, want ERANGE", err)
	}
	if n := atomic.LoadInt32(rangedReads); n != 1 {
		t.Fatalf("read past the end of the object was sent %v times, want 1", n)
	}
}

func TestReadWithinObjectStillSucceeds(t *testing.T) {
	inode, rangedReads := newShortReadTestInode(t)

	err := readFromServer(inode, shortReadObjectSize)

	if err != nil {
		t.Fatalf("read of the whole object returned %v", err)
	}
	if n := atomic.LoadInt32(rangedReads); n != 1 {
		t.Fatalf("read of the whole object was sent %v times, want 1", n)
	}
	inode.mu.Lock()
	_, _, err = inode.buffers.GetData(0, shortReadObjectSize, false)
	inode.mu.Unlock()
	if err != nil {
		t.Fatalf("data of the whole object is not cached: %v", err)
	}
}
