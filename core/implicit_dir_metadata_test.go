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
	"syscall"

	"github.com/tigrisdata/tigrisfs/core/cfg"
	. "gopkg.in/check.v1"
)

type ImplicitDirMetadataTest struct{}

var _ = Suite(&ImplicitDirMetadataTest{})

func dirWithoutObject(heads *int) *Inode {
	fs := &Goofys{flags: cfg.DefaultFlags()}
	fs.setCloud(NewTestBackend(&TestBackend{
		HeadBlobFunc: func(*HeadBlobInput) (*HeadBlobOutput, error) {
			*heads++
			return nil, syscall.ENOENT
		},
	}))
	root := NewInode(fs, nil, "")
	root.ToDir()
	dir := NewInode(fs, root, "listed-only")
	dir.ToDir()

	return dir
}

func (s *ImplicitDirMetadataTest) TestSetUserMetaOnDirWithoutObject(t *C) {
	heads := 0
	dir := dirWithoutObject(&heads)
	dir.mu.Lock()
	defer dir.mu.Unlock()

	t.Assert(dir.userMetadata, IsNil)

	err := dir.setUserMeta(dir.fs.flags.MtimeAttr, []byte("1765411200"))
	t.Assert(err, IsNil)
	t.Assert(heads, Equals, 1)
	t.Assert(dir.dir.ImplicitDir, Equals, true)
	t.Assert(string(dir.userMetadata[dir.fs.flags.MtimeAttr]), Equals, "1765411200")
	t.Assert(dir.userMetadataDirty, Equals, 2)
}

func (s *ImplicitDirMetadataTest) TestFillXattrOnDirWithoutObjectLeavesEmptyMap(t *C) {
	heads := 0
	dir := dirWithoutObject(&heads)
	dir.mu.Lock()
	defer dir.mu.Unlock()

	t.Assert(dir.fillXattr(), IsNil)
	t.Assert(dir.userMetadata, NotNil)
	t.Assert(dir.userMetadata, HasLen, 0)

	t.Assert(dir.fillXattr(), IsNil)
	t.Assert(heads, Equals, 1)
}

func (s *ImplicitDirMetadataTest) TestFillXattrKeepsMetadataSetDuringHead(t *C) {
	fs := &Goofys{flags: cfg.DefaultFlags()}
	root := NewInode(fs, nil, "")
	root.ToDir()
	dir := NewInode(fs, root, "listed-only")
	dir.ToDir()
	fs.setCloud(NewTestBackend(&TestBackend{
		HeadBlobFunc: func(*HeadBlobInput) (*HeadBlobOutput, error) {
			dir.mu.Lock()
			dir.userMetadata = map[string][]byte{"concurrent": []byte("kept")}
			dir.mu.Unlock()

			return nil, syscall.ENOENT
		},
	}))
	dir.mu.Lock()
	defer dir.mu.Unlock()

	t.Assert(dir.fillXattr(), IsNil)
	t.Assert(string(dir.userMetadata["concurrent"]), Equals, "kept")
}
