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
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jacobsa/fuse/fuseops"

	"github.com/tigrisdata/tigrisfs/core/cfg"
)

const shortReadObjectSize = 600

func shortReadObject() []byte {
	object := make([]byte, shortReadObjectSize)
	for i := range object {
		object[i] = byte(i%251) + 1
	}
	return object
}

type shortReadIntercept func(w http.ResponseWriter, r *http.Request, rangedRead int32) bool

func newShortReadTestInode(t *testing.T, intercept shortReadIntercept) (*Inode, *int32) {
	t.Helper()
	s3 := &fakeObjectS3{
		objects: map[string][]byte{"/testbucket/file": shortReadObject()},
		uploads: map[string]map[int]fakeS3Part{},
	}
	var rangedReads int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.Header.Get("Range") != "" {
			n := atomic.AddInt32(&rangedReads, 1)
			if intercept != nil && intercept(w, r, n) {
				return
			}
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

func dropBodyOfFirstRead(w http.ResponseWriter, r *http.Request, rangedRead int32) bool {
	if rangedRead != 1 {
		return false
	}
	w.Header().Set("Content-Length", strconv.Itoa(shortReadObjectSize))
	w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", shortReadObjectSize-1, shortReadObjectSize))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(shortReadObject()[:shortReadObjectSize/2])
	w.(http.Flusher).Flush()
	panic(http.ErrAbortHandler)
}

type noLengthBackend struct {
	StorageBackend
}

func (b noLengthBackend) GetBlob(param *GetBlobInput) (*GetBlobOutput, error) {
	out, err := b.StorageBackend.GetBlob(param)
	if out != nil {
		out.Size = 0
	}
	return out, err
}

func readFromBackend(inode *Inode, cloud StorageBackend, size uint64) error {
	_, key := inode.cloud()
	req := &pendingRead{Range: Range{End: size}}
	req.forFlush.Store(true)
	inode.retryRead(cloud, key, req)
	inode.mu.Lock()
	defer inode.mu.Unlock()
	return inode.readError
}

func assertWholeObjectCached(t *testing.T, inode *Inode) {
	t.Helper()
	inode.mu.Lock()
	defer inode.mu.Unlock()
	data, _, err := inode.buffers.GetData(0, shortReadObjectSize, false)
	if err != nil {
		t.Fatalf("data of the whole object is not cached: %v", err)
	}
	if cached := bytes.Join(data, nil); !bytes.Equal(cached, shortReadObject()) {
		t.Fatalf("cached data differs from the object: got %v bytes", len(cached))
	}
}

func readFromServer(inode *Inode, size uint64) error {
	cloud, _ := inode.cloud()
	return readFromBackend(inode, cloud, size)
}

func TestReadPastObjectEndIsNotRetried(t *testing.T) {
	inode, rangedReads := newShortReadTestInode(t, nil)

	err := readFromServer(inode, 2*shortReadObjectSize)

	if err != syscall.ERANGE {
		t.Fatalf("read past the end of the object returned %v, want ERANGE", err)
	}
	if n := atomic.LoadInt32(rangedReads); n != 1 {
		t.Fatalf("read past the end of the object was sent %v times, want 1", n)
	}
}

func TestReadWithinObjectStillSucceeds(t *testing.T) {
	inode, rangedReads := newShortReadTestInode(t, nil)

	err := readFromServer(inode, shortReadObjectSize)

	if err != nil {
		t.Fatalf("read of the whole object returned %v", err)
	}
	if n := atomic.LoadInt32(rangedReads); n != 1 {
		t.Fatalf("read of the whole object was sent %v times, want 1", n)
	}
	assertWholeObjectCached(t, inode)
}

func TestReadWithDroppedBodyIsRetried(t *testing.T) {
	inode, rangedReads := newShortReadTestInode(t, dropBodyOfFirstRead)

	err := readFromServer(inode, shortReadObjectSize)

	if err != nil {
		t.Fatalf("read after a dropped body returned %v", err)
	}
	if n := atomic.LoadInt32(rangedReads); n != 2 {
		t.Fatalf("read after a dropped body was sent %v times, want 2", n)
	}
	assertWholeObjectCached(t, inode)
}

func TestReadFromBackendWithoutLengthStillSucceeds(t *testing.T) {
	inode, rangedReads := newShortReadTestInode(t, nil)
	cloud, _ := inode.cloud()

	err := readFromBackend(inode, noLengthBackend{cloud}, shortReadObjectSize)

	if err != nil {
		t.Fatalf("read from a backend that reports no length returned %v", err)
	}
	if n := atomic.LoadInt32(rangedReads); n != 1 {
		t.Fatalf("read from a backend that reports no length was sent %v times, want 1", n)
	}
	assertWholeObjectCached(t, inode)
}
