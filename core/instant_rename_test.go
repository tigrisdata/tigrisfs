// Copyright 2026 Tigris Data, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package core

import (
	"context"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jacobsa/fuse/fuseops"
	"github.com/tigrisdata/tigrisfs/core/cfg"
	. "gopkg.in/check.v1"
)

type InstantRenameTest struct{}

var _ = Suite(&InstantRenameTest{})

type renameStore struct {
	mu       sync.Mutex
	objects  map[string]string
	renames  []string
	reads    []string
	onRename func(call int, commit func() error) error
	onGet    func(key string)
}

func newRenameStore(objects map[string]string) *renameStore {
	return &renameStore{objects: objects}
}

func (s *renameStore) item(key string) (BlobItemOutput, bool) {
	content, ok := s.objects[key]
	if !ok {
		return BlobItemOutput{}, false
	}
	modified := time.Unix(1700000000, 0)
	return BlobItemOutput{
		Key:          PString(key),
		ETag:         PString(`"` + content + `"`),
		LastModified: &modified,
		Size:         uint64(len(content)),
	}, true
}

func (s *renameStore) head(param *HeadBlobInput) (*HeadBlobOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.item(param.Key)
	if !ok {
		return nil, syscall.ENOENT
	}
	return &HeadBlobOutput{BlobItemOutput: item}, nil
}

func (s *renameStore) list(param *ListBlobsInput) (*ListBlobsOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := &ListBlobsOutput{}
	for _, key := range s.sortedKeys() {
		if !strings.HasPrefix(key, NilStr(param.Prefix)) || key <= NilStr(param.StartAfter) {
			continue
		}
		item, _ := s.item(key)
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func (s *renameStore) get(param *GetBlobInput) (*GetBlobOutput, error) {
	s.mu.Lock()
	onGet := s.onGet
	s.mu.Unlock()
	if onGet != nil {
		onGet(param.Key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = append(s.reads, param.Key)
	item, ok := s.item(param.Key)
	if !ok {
		return nil, syscall.ENOENT
	}
	content := s.objects[param.Key][param.Start:]
	if param.Count > 0 && param.Count < uint64(len(content)) {
		content = content[:param.Count]
	}
	return &GetBlobOutput{
		HeadBlobOutput: HeadBlobOutput{BlobItemOutput: item},
		Body:           io.NopCloser(strings.NewReader(content)),
	}, nil
}

func (s *renameStore) rename(param *RenameBlobInput) (*RenameBlobOutput, error) {
	s.mu.Lock()
	s.renames = append(s.renames, param.Source+" -> "+param.Destination)
	call := len(s.renames)
	onRename := s.onRename
	s.mu.Unlock()
	commit := func() error { return s.move(param.Source, param.Destination) }
	if onRename == nil {
		return &RenameBlobOutput{}, commit()
	}
	return &RenameBlobOutput{}, onRename(call, commit)
}

func (s *renameStore) move(from, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	content, ok := s.objects[from]
	if !ok {
		return syscall.ENOENT
	}
	delete(s.objects, from)
	s.objects[to] = content
	return nil
}

func (s *renameStore) remove(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
}

func (s *renameStore) sortedKeys() []string {
	keys := make([]string, 0, len(s.objects))
	for key := range s.objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (s *renameStore) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sortedKeys()
}

func (s *renameStore) renameCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.renames...)
}

func (s *renameStore) readCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reads...)
}

func (s *renameStore) mount(t *C) *Goofys {
	flags := cfg.DefaultFlags()
	flags.StatCacheTTL = time.Minute
	flags.RetryInterval = 10 * time.Millisecond
	backend := &TestBackend{
		err:            syscall.ENOSYS,
		capabilities:   &Capabilities{Name: "s3", MaxMultipartSize: 5 * 1024 * 1024 * 1024, IsTigris: true},
		HeadBlobFunc:   s.head,
		ListBlobsFunc:  s.list,
		GetBlobFunc:    s.get,
		RenameBlobFunc: s.rename,
	}
	fs, err := newGoofys(context.Background(), "test", flags, func(string, *cfg.FlagStorage) (StorageBackend, error) {
		return backend, nil
	})
	t.Assert(err, IsNil)
	return fs
}

func rootOf(fs *Goofys) *Inode {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	return fs.inodes[fuseops.RootInodeID]
}

func renameInRoot(t *C, fs *Goofys, from, to string) *Inode {
	file, err := fs.LookupPath(from)
	t.Assert(err, IsNil)
	root := rootOf(fs)
	t.Assert(root.Rename(from, root, to), IsNil)
	return file
}

func assertSettledAt(t *C, fs *Goofys, file *Inode, name string) {
	waitUntilSettled(t, fs, file)
	root := rootOf(fs)
	t.Assert(root.findChild(name), Equals, file)
	file.mu.Lock()
	defer file.mu.Unlock()
	t.Assert(file.Name, Equals, name)
	t.Assert(file.oldParent, IsNil)
	t.Assert(file.renamingTo, Equals, false)
	t.Assert(file.CacheState, Equals, ST_CACHED)
	root.mu.Lock()
	defer root.mu.Unlock()
	t.Assert(root.dir.DeletedChildren, HasLen, 0)
	t.Assert(atomic.LoadInt64(&root.dir.ModifiedChildren), Equals, int64(0))
}

func waitUntilSettled(t *C, fs *Goofys, file *Inode) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		file.mu.Lock()
		settled := file.oldParent == nil && file.CacheState == ST_CACHED && file.IsFlushing == 0
		file.mu.Unlock()
		if settled {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%v never finished its rename", file.FullName())
		}
		fs.WakeupFlusher()
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *renameStore) failFirstRename(fs **Goofys, commitFirst bool, thenRename [2]string) {
	s.onRename = func(call int, commit func() error) error {
		if call != 1 {
			return commit()
		}
		if commitFirst {
			if err := commit(); err != nil {
				return err
			}
		}
		root := rootOf(*fs)
		if err := root.Rename(thenRename[0], root, thenRename[1]); err != nil {
			return err
		}
		return syscall.EIO
	}
}

func waitUntilGone(t *C, fs *Goofys, name string) {
	deadline := time.Now().Add(10 * time.Second)
	for rootOf(fs).findChild(name) != nil {
		if time.Now().After(deadline) {
			t.Fatalf("%v is still in the directory", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *renameStore) holdAnswerAfterCommit() (committed chan struct{}, answer chan struct{}) {
	committed = make(chan struct{})
	answer = make(chan struct{})
	s.onRename = func(call int, commit func() error) error {
		err := commit()
		close(committed)
		<-answer
		return err
	}
	return committed, answer
}

func (s *InstantRenameTest) TestRenameIsOneRequest(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	fs := store.mount(t)
	defer fs.Shutdown()

	file := renameInRoot(t, fs, "a", "b")
	t.Assert(file.SyncFile(), IsNil)

	t.Assert(store.renameCalls(), DeepEquals, []string{"a -> b"})
	t.Assert(store.keys(), DeepEquals, []string{"b"})
	assertSettledAt(t, fs, file, "b")
}

func (s *InstantRenameTest) TestRenameWhoseAnswerWasLostKeepsFile(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	store.onRename = func(call int, commit func() error) error {
		t.Check(commit(), IsNil)
		return syscall.ENOENT
	}
	fs := store.mount(t)
	defer fs.Shutdown()

	file := renameInRoot(t, fs, "a", "b")
	t.Assert(file.SyncFile(), IsNil)

	t.Assert(store.renameCalls(), DeepEquals, []string{"a -> b"})
	assertSettledAt(t, fs, file, "b")
}

func (s *InstantRenameTest) TestRenameOfRemotelyDeletedFileDropsIt(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	fs := store.mount(t)
	defer fs.Shutdown()

	_, err := fs.LookupPath("a")
	t.Assert(err, IsNil)
	store.remove("a")
	renameInRoot(t, fs, "a", "b")

	waitUntilGone(t, fs, "b")
	t.Assert(store.keys(), HasLen, 0)
}

func (s *InstantRenameTest) TestRenameOfRemotelyDeletedFileIgnoresOtherObjectAtTarget(t *C) {
	store := newRenameStore(map[string]string{"a": "data", "b": "unrelated"})
	fs := store.mount(t)
	defer fs.Shutdown()

	_, err := fs.LookupPath("a")
	t.Assert(err, IsNil)
	store.remove("a")
	renameInRoot(t, fs, "a", "b")

	waitUntilGone(t, fs, "b")
	t.Assert(store.keys(), DeepEquals, []string{"b"})
}

func (s *InstantRenameTest) TestRenameBackWhileInFlightMovesObjectBack(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	started := make(chan struct{})
	proceed := make(chan struct{})
	store.onRename = func(call int, commit func() error) error {
		if call == 1 {
			close(started)
			<-proceed
		}
		return commit()
	}
	fs := store.mount(t)
	defer fs.Shutdown()

	file := renameInRoot(t, fs, "a", "b")
	<-started
	root := rootOf(fs)
	t.Assert(root.Rename("b", root, "a"), IsNil)
	close(proceed)
	t.Assert(file.SyncFile(), IsNil)

	t.Assert(store.renameCalls(), DeepEquals, []string{"a -> b", "b -> a"})
	t.Assert(store.keys(), DeepEquals, []string{"a"})
	assertSettledAt(t, fs, file, "a")
}

func (s *InstantRenameTest) TestReadBeforeRenameAnswerFollowsObject(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	committed, answer := store.holdAnswerAfterCommit()
	fs := store.mount(t)
	defer fs.Shutdown()

	file := renameInRoot(t, fs, "a", "b")
	<-committed

	fh, err := file.OpenFile()
	t.Assert(err, IsNil)
	data, n, err := fh.ReadFile(0, 4)
	t.Assert(err, IsNil)
	t.Assert(n, Equals, 4)
	t.Assert(string(data[0]), Equals, "data")
	fh.Release()
	t.Assert(store.readCalls(), DeepEquals, []string{"a", "b"})

	close(answer)
	t.Assert(file.SyncFile(), IsNil)
	assertSettledAt(t, fs, file, "b")
}

func (s *InstantRenameTest) TestMetadataLookupBeforeRenameAnswerFollowsObject(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	committed, answer := store.holdAnswerAfterCommit()
	fs := store.mount(t)
	defer fs.Shutdown()

	file := renameInRoot(t, fs, "a", "b")
	<-committed

	file.mu.Lock()
	file.userMetadata = nil
	err := file.fillXattr()
	metadata := file.userMetadata
	file.mu.Unlock()
	t.Assert(err, IsNil)
	t.Assert(metadata, NotNil)

	close(answer)
	t.Assert(file.SyncFile(), IsNil)
}

func (s *InstantRenameTest) TestFailedRenameThatLandedIsFoundAfterAnotherRename(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	var fs *Goofys
	store.failFirstRename(&fs, true, [2]string{"b", "c"})
	fs = store.mount(t)
	defer fs.Shutdown()

	file := renameInRoot(t, fs, "a", "b")
	waitUntilSettled(t, fs, file)

	t.Assert(store.renameCalls(), DeepEquals, []string{"a -> b", "a -> c", "b -> c"})
	t.Assert(store.keys(), DeepEquals, []string{"c"})
	assertSettledAt(t, fs, file, "c")
}

func (s *InstantRenameTest) TestFailedRenameThatLandedIsUndoneAfterRenameBack(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	var fs *Goofys
	store.failFirstRename(&fs, true, [2]string{"b", "a"})
	fs = store.mount(t)
	defer fs.Shutdown()

	file := renameInRoot(t, fs, "a", "b")
	waitUntilSettled(t, fs, file)

	t.Assert(store.renameCalls(), DeepEquals, []string{"a -> b", "b -> a"})
	t.Assert(store.keys(), DeepEquals, []string{"a"})
	assertSettledAt(t, fs, file, "a")
}

func (s *InstantRenameTest) TestFailedRenameThatNeverLandedLeavesNoTraceAfterRenameBack(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	var fs *Goofys
	store.failFirstRename(&fs, false, [2]string{"b", "a"})
	fs = store.mount(t)
	defer fs.Shutdown()

	file := renameInRoot(t, fs, "a", "b")
	waitUntilSettled(t, fs, file)

	t.Assert(store.renameCalls(), DeepEquals, []string{"a -> b"})
	t.Assert(store.keys(), DeepEquals, []string{"a"})
	assertSettledAt(t, fs, file, "a")
}

func (s *InstantRenameTest) TestReadFollowsObjectToIntermediateName(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	committed, answer := store.holdAnswerAfterCommit()
	fs := store.mount(t)
	defer fs.Shutdown()

	file := renameInRoot(t, fs, "a", "b")
	<-committed
	root := rootOf(fs)
	t.Assert(root.Rename("b", root, "c"), IsNil)

	fh, err := file.OpenFile()
	t.Assert(err, IsNil)
	data, n, err := fh.ReadFile(0, 4)
	t.Assert(err, IsNil)
	t.Assert(n, Equals, 4)
	t.Assert(string(data[0]), Equals, "data")
	fh.Release()
	t.Assert(store.readCalls(), DeepEquals, []string{"a", "b"})

	store.mu.Lock()
	store.onRename = nil
	store.mu.Unlock()
	close(answer)
	waitUntilSettled(t, fs, file)
	t.Assert(store.keys(), DeepEquals, []string{"c"})
	assertSettledAt(t, fs, file, "c")
}

func (s *InstantRenameTest) TestListingSeesBothNamesAsChangingDuringRename(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	var fs *Goofys
	var changing [2]int
	store.onRename = func(call int, commit func() error) error {
		fs.mu.RLock()
		changing = [2]int{fs.inflightChanges["a"], fs.inflightChanges["b"]}
		fs.mu.RUnlock()
		return commit()
	}
	fs = store.mount(t)
	defer fs.Shutdown()

	file := renameInRoot(t, fs, "a", "b")
	t.Assert(file.SyncFile(), IsNil)

	t.Assert(changing, Equals, [2]int{1, 1})
}

func (s *InstantRenameTest) TestReadSkipsAnotherFileAtAnEarlierTarget(t *C) {
	store := newRenameStore(map[string]string{"a": "data", "c": "else"})
	var fs *Goofys
	retrySent := make(chan struct{})
	answer := make(chan struct{})
	store.onRename = func(call int, commit func() error) error {
		switch call {
		case 1:
			if err := commit(); err != nil {
				return err
			}
			root := rootOf(fs)
			if err := root.Rename("b", root, "c"); err != nil {
				return err
			}
			return syscall.EIO
		case 2:
			close(retrySent)
			<-answer
		}
		return commit()
	}
	fs = store.mount(t)
	defer fs.Shutdown()

	_, err := fs.LookupPath("c")
	t.Assert(err, IsNil)
	file := renameInRoot(t, fs, "a", "b")
	<-retrySent
	root := rootOf(fs)
	t.Assert(root.Rename("c", root, "d"), IsNil)

	fh, err := file.OpenFile()
	t.Assert(err, IsNil)
	data, n, err := fh.ReadFile(0, 4)
	t.Assert(err, IsNil)
	t.Assert(n, Equals, 4)
	t.Assert(string(data[0]), Equals, "data")
	fh.Release()
	t.Assert(store.readCalls(), DeepEquals, []string{"a", "b"})

	userMetadata, err := file.GetXattr("s3.etag")
	t.Assert(err, IsNil)
	t.Assert(string(userMetadata), Equals, `"data"`)

	close(answer)
	assertSettledAt(t, fs, file, "d")
	store.mu.Lock()
	t.Assert(store.objects["d"], Equals, "data")
	store.mu.Unlock()
}

func (s *InstantRenameTest) TestListingOfReplacedFileDoesNotHideWhereRenameLanded(t *C) {
	store := newRenameStore(map[string]string{"a": "data", "b": "else"})
	var fs *Goofys
	var file *Inode
	store.onRename = func(call int, commit func() error) error {
		if call != 1 {
			return commit()
		}
		store.mu.Lock()
		replaced, _ := store.item("b")
		store.mu.Unlock()
		file.SetFromBlobItem(&replaced)
		if err := commit(); err != nil {
			return err
		}
		return syscall.EIO
	}
	fs = store.mount(t)
	defer fs.Shutdown()

	var err error
	file, err = fs.LookupPath("a")
	t.Assert(err, IsNil)
	_, err = fs.LookupPath("b")
	t.Assert(err, IsNil)
	root := rootOf(fs)
	t.Assert(root.Rename("a", root, "b"), IsNil)

	assertSettledAt(t, fs, file, "b")
	t.Assert(store.renameCalls(), DeepEquals, []string{"a -> b", "a -> b"})
	store.mu.Lock()
	t.Assert(store.objects["b"], Equals, "data")
	store.mu.Unlock()
	file.mu.Lock()
	t.Assert(file.knownETag, Equals, `"data"`)
	t.Assert(string(file.s3Metadata["etag"]), Equals, `"data"`)
	file.mu.Unlock()
}

func (s *InstantRenameTest) TestReadFollowsObjectThatMovesWhileBeingRead(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	committed, answer := store.holdAnswerAfterCommit()
	fs := store.mount(t)
	defer fs.Shutdown()

	file := renameInRoot(t, fs, "a", "b")
	<-committed
	root := rootOf(fs)
	t.Assert(root.Rename("b", root, "c"), IsNil)
	moved := false
	store.mu.Lock()
	store.onGet = func(key string) {
		if key == "b" && !moved {
			moved = true
			_ = store.move("b", "c")
		}
	}
	store.mu.Unlock()

	fh, err := file.OpenFile()
	t.Assert(err, IsNil)
	data, n, err := fh.ReadFile(0, 4)
	t.Assert(err, IsNil)
	t.Assert(n, Equals, 4)
	t.Assert(string(data[0]), Equals, "data")
	fh.Release()
	t.Assert(store.readCalls(), DeepEquals, []string{"a", "b", "c"})

	store.mu.Lock()
	store.onRename = nil
	store.mu.Unlock()
	close(answer)
	assertSettledAt(t, fs, file, "c")
	t.Assert(store.keys(), DeepEquals, []string{"c"})
}

func (s *InstantRenameTest) TestReadStartedBeforeRenameFindsObjectSavedAgainSince(t *C) {
	store := newRenameStore(map[string]string{"a": "data"})
	fs := store.mount(t)
	defer fs.Shutdown()

	file, err := fs.LookupPath("a")
	t.Assert(err, IsNil)
	renamed := false
	store.onGet = func(key string) {
		if key != "a" || renamed {
			return
		}
		renamed = true
		root := rootOf(fs)
		if root.Rename("a", root, "b") != nil {
			return
		}
		waitUntilSettled(t, fs, file)
		store.mu.Lock()
		store.objects["b"] = "DATA"
		store.mu.Unlock()
		file.mu.Lock()
		file.updateFromFlush(4, PString(`"DATA"`), nil, nil)
		file.mu.Unlock()
	}

	fh, err := file.OpenFile()
	t.Assert(err, IsNil)
	data, n, err := fh.ReadFile(0, 4)
	t.Assert(err, IsNil)
	t.Assert(n, Equals, 4)
	t.Assert(string(data[0]), Equals, "DATA")
	fh.Release()
	t.Assert(store.readCalls(), DeepEquals, []string{"a", "b"})
	assertSettledAt(t, fs, file, "b")
}
