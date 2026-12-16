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

//go:build !windows

package core

import (
	"context"
	"sort"
	"syscall"
	"time"

	"github.com/jacobsa/fuse/fuseops"
	. "gopkg.in/check.v1"

	"github.com/tigrisdata/tigrisfs/core/cfg"
)

type EvictorTest struct {
	goofys      *Goofys
	fs          *GoofysFuse
	invalidated []string
}

var _ = Suite(&EvictorTest{})

func (s *EvictorTest) SetUpTest(t *C) {
	s.mount(t, cfg.DefaultFlags().DirEntryLimit)
}

func (s *EvictorTest) TearDownTest(t *C) {
	s.goofys.Shutdown()
}

func (s *EvictorTest) mount(t *C, dirEntryLimit int) {
	s.goofys = newEvictorTestFs(t, dirEntryLimit)
	s.fs = NewGoofysFuse(s.goofys)
	s.invalidated = nil
	s.goofys.NotifyCallback = s.recordInvalidations
}

func (s *EvictorTest) remountWithDirLimit(t *C, dirEntryLimit int) {
	s.goofys.Shutdown()
	s.mount(t, dirEntryLimit)
}

func newEvictorTestFs(t *C, dirEntryLimit int) *Goofys {
	flags := cfg.DefaultFlags()
	flags.DirEntryLimit = dirEntryLimit
	backend := &TestBackend{err: syscall.ENOSYS}
	goofys, err := newGoofys(context.Background(), "test", flags,
		func(string, *cfg.FlagStorage) (StorageBackend, error) {
			return backend, nil
		})
	t.Assert(err, IsNil)
	return goofys
}

func (s *EvictorTest) recordInvalidations(notifications []interface{}) {
	for _, n := range notifications {
		s.invalidated = append(s.invalidated, n.(*fuseops.NotifyInvalEntry).Name)
	}
}

func addExpiredInode(goofys *Goofys, name string, isDir bool) *Inode {
	root := goofys.getInodeOrDie(fuseops.RootInodeID)
	inode := NewInode(goofys, root, name)
	if isDir {
		inode.ToDir()
	}
	root.mu.Lock()
	goofys.insertInode(root, inode)
	root.mu.Unlock()
	inode.mu.Lock()
	inode.SetExpireTime(time.Now().Add(-time.Second))
	inode.mu.Unlock()
	return inode
}

func addKernelHeldInode(goofys *Goofys, name string, isDir bool) *Inode {
	inode := addExpiredInode(goofys, name, isDir)
	inode.Ref()
	return inode
}

func (s *EvictorTest) forget(t *C, inode *Inode) {
	err := s.fs.ForgetInode(context.Background(), &fuseops.ForgetInodeOp{Inode: inode.Id, N: 1})
	t.Assert(err, IsNil)
}

func (s *EvictorTest) isTracked(inode *Inode) bool {
	s.goofys.mu.RLock()
	defer s.goofys.mu.RUnlock()
	return s.goofys.inodes[inode.Id] == inode
}

func (s *EvictorTest) runPass(inodes ...*Inode) (evicted int) {
	pass := newEvictPass()
	ids := make([]fuseops.InodeID, 0, len(inodes))
	for _, inode := range inodes {
		ids = append(ids, inode.Id)
	}
	evicted = s.goofys.evictScanned(ids, pass)
	s.goofys.trimHeldDirs(pass)
	return evicted
}

func (s *EvictorTest) TestUnreferencedEntryIsEvicted(t *C) {
	file := addExpiredInode(s.goofys, "file", false)

	t.Assert(s.goofys.EvictEntry(file.Id), Equals, true)
	t.Assert(s.isTracked(file), Equals, false)
	t.Assert(s.invalidated, HasLen, 0)
}

func (s *EvictorTest) TestKernelHeldFileIsEvictedOnlyAfterForget(t *C) {
	file := addKernelHeldInode(s.goofys, "file", false)

	t.Assert(s.goofys.EvictEntry(file.Id), Equals, false)
	t.Assert(s.isTracked(file), Equals, true)
	t.Assert(s.invalidated, DeepEquals, []string{"file"})

	t.Assert(s.goofys.EvictEntry(file.Id), Equals, false)
	t.Assert(s.invalidated, DeepEquals, []string{"file"})

	s.forget(t, file)
	t.Assert(s.goofys.EvictEntry(file.Id), Equals, true)
	t.Assert(s.isTracked(file), Equals, false)
}

func (s *EvictorTest) TestKernelHeldFileIsAskedAgainAfterNewLookup(t *C) {
	file := addKernelHeldInode(s.goofys, "file", false)
	t.Assert(s.goofys.EvictEntry(file.Id), Equals, false)

	file.Ref()
	t.Assert(s.goofys.EvictEntry(file.Id), Equals, false)
	t.Assert(s.invalidated, DeepEquals, []string{"file", "file"})
}

func (s *EvictorTest) TestKernelHeldFileIsAskedAgainAfterPartialForget(t *C) {
	file := addKernelHeldInode(s.goofys, "file", false)
	file.Ref()
	t.Assert(s.goofys.EvictEntry(file.Id), Equals, false)

	s.forget(t, file)
	t.Assert(s.goofys.EvictEntry(file.Id), Equals, false)
	t.Assert(s.invalidated, DeepEquals, []string{"file", "file"})
}

func renameInTestCache(inode *Inode, name string) {
	parent := inode.Parent
	parent.mu.Lock()
	inode.mu.Lock()
	inode.Ref()
	parent.removeChildUnlocked(inode)
	inode.Name = name
	parent.insertChildUnlocked(inode)
	inode.DeRef(1)
	inode.mu.Unlock()
	parent.mu.Unlock()
}

func (s *EvictorTest) TestFileRenamedBeforeTheRequestIsAskedAtItsNewName(t *C) {
	file := addKernelHeldInode(s.goofys, "file", false)
	_, held := s.goofys.evictOrHold(file.Id)
	t.Assert(held, NotNil)

	renameInTestCache(file, "renamed")
	s.goofys.askKernelToForget([]*heldEntry{held})
	t.Assert(s.invalidated, HasLen, 0)

	t.Assert(s.goofys.EvictEntry(file.Id), Equals, false)
	t.Assert(s.invalidated, DeepEquals, []string{"renamed"})
}

func (s *EvictorTest) TestFileRenamedAfterTheRequestIsAskedAgain(t *C) {
	file := addKernelHeldInode(s.goofys, "file", false)
	t.Assert(s.goofys.EvictEntry(file.Id), Equals, false)

	renameInTestCache(file, "renamed")
	t.Assert(s.goofys.EvictEntry(file.Id), Equals, false)
	t.Assert(s.invalidated, DeepEquals, []string{"file", "renamed"})
}

func (s *EvictorTest) TestEntryThatReplacedAHeldOneIsNotInvalidated(t *C) {
	dir := addKernelHeldInode(s.goofys, "dir", true)
	_, held := s.goofys.evictOrHold(dir.Id)
	t.Assert(held, NotNil)

	renameInTestCache(dir, "moved")
	addKernelHeldInode(s.goofys, "dir", true)
	s.goofys.askKernelToForget([]*heldEntry{held})
	t.Assert(s.invalidated, HasLen, 0)
}

func (s *EvictorTest) TestNegativeDirLimitInvalidatesEveryHeldDir(t *C) {
	s.remountWithDirLimit(t, -1)
	a := addKernelHeldInode(s.goofys, "a", true)
	b := addKernelHeldInode(s.goofys, "b", true)

	t.Assert(s.runPass(a, b), Equals, 0)
	t.Assert(s.invalidated, HasLen, 2)
}

func (s *EvictorTest) TestKernelHeldDirStaysUsable(t *C) {
	dir := addKernelHeldInode(s.goofys, "dir", true)

	t.Assert(s.goofys.EvictEntry(dir.Id), Equals, false)
	t.Assert(s.isTracked(dir), Equals, true)
	t.Assert(s.invalidated, HasLen, 0)

	err := s.fs.GetInodeAttributes(context.Background(), &fuseops.GetInodeAttributesOp{Inode: dir.Id})
	t.Assert(err, IsNil)
	err = s.fs.OpenDir(context.Background(), &fuseops.OpenDirOp{Inode: dir.Id})
	t.Assert(err, IsNil)
}

func (s *EvictorTest) TestKernelHeldDirIsEvictedAfterForget(t *C) {
	dir := addKernelHeldInode(s.goofys, "dir", true)
	t.Assert(s.goofys.EvictEntry(dir.Id), Equals, false)

	s.forget(t, dir)
	t.Assert(s.goofys.EvictEntry(dir.Id), Equals, true)
	t.Assert(s.isTracked(dir), Equals, false)
}

func (s *EvictorTest) TestDirsAboveTheLimitAreInvalidatedOnce(t *C) {
	s.remountWithDirLimit(t, 1)
	dirs := []*Inode{
		addKernelHeldInode(s.goofys, "a", true),
		addKernelHeldInode(s.goofys, "b", true),
		addKernelHeldInode(s.goofys, "c", true),
	}

	t.Assert(s.runPass(dirs...), Equals, 0)
	t.Assert(s.invalidated, HasLen, 2)

	t.Assert(s.runPass(dirs...), Equals, 0)
	t.Assert(s.invalidated, HasLen, 2)

	asked := map[string]bool{s.invalidated[0]: true, s.invalidated[1]: true}
	for _, dir := range dirs {
		if asked[dir.Name] {
			s.forget(t, dir)
		}
	}
	t.Assert(s.runPass(dirs...), Equals, 2)

	var kept []string
	for _, dir := range dirs {
		if s.isTracked(dir) {
			kept = append(kept, dir.Name)
		}
	}
	t.Assert(kept, HasLen, 1)
	t.Assert(asked[kept[0]], Equals, false)
}

func (s *EvictorTest) TestDirsWithinTheLimitAreNotInvalidated(t *C) {
	s.remountWithDirLimit(t, 2)
	a := addKernelHeldInode(s.goofys, "a", true)
	b := addKernelHeldInode(s.goofys, "b", true)

	t.Assert(s.runPass(a, b), Equals, 0)
	t.Assert(s.invalidated, HasLen, 0)
}

func (s *EvictorTest) TestHeldFilesDoNotCountAgainstTheDirLimit(t *C) {
	s.remountWithDirLimit(t, 1)
	dir := addKernelHeldInode(s.goofys, "dir", true)
	file1 := addKernelHeldInode(s.goofys, "file1", false)
	file2 := addKernelHeldInode(s.goofys, "file2", false)

	t.Assert(s.runPass(dir, file1, file2), Equals, 0)
	sort.Strings(s.invalidated)
	t.Assert(s.invalidated, DeepEquals, []string{"file1", "file2"})
}

func (s *EvictorTest) TestKernelHeldEntryIsEvictedWhenTheKernelSendsNoForgets(t *C) {
	goofys := newEvictorTestFs(t, cfg.DefaultFlags().DirEntryLimit)
	defer goofys.Shutdown()
	file := addKernelHeldInode(goofys, "file", false)

	t.Assert(goofys.EvictEntry(file.Id), Equals, true)
}
