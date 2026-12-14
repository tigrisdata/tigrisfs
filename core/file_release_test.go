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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tigrisdata/tigrisfs/core/cfg"
)

func newReleaseTestDir(fs *Goofys, name string) *Inode {
	return &Inode{fs: fs, Name: name, dir: &DirInodeData{}}
}

func modifiedChildren(dir *Inode) int64 {
	return atomic.LoadInt64(&dir.dir.ModifiedChildren)
}

func TestReleaseWaitsForInodeLockDuringRename(t *testing.T) {
	fs := &Goofys{flags: &cfg.FlagStorage{}}
	fs.flusherCond = sync.NewCond(&fs.flusherMu)
	oldDir := newReleaseTestDir(fs, "old")
	newDir := newReleaseTestDir(fs, "new")
	file := &Inode{fs: fs, Name: "file", Parent: oldDir}

	fh, err := file.OpenFile()
	if err != nil {
		t.Fatalf("OpenFile returned an error: %v", err)
	}
	if n := modifiedChildren(oldDir); n != 1 {
		t.Fatalf("open file should protect its parent once, got %v", n)
	}

	file.mu.Lock()
	released := make(chan struct{})
	go func() {
		fh.Release()
		close(released)
	}()
	select {
	case <-released:
		file.mu.Unlock()
		t.Fatal("Release finished while the inode lock was held")
	case <-time.After(100 * time.Millisecond):
	}
	if atomic.LoadInt32(&file.fileHandles) > 0 {
		oldDir.addModified(-1)
		newDir.addModified(1)
	}
	file.Parent = newDir
	file.mu.Unlock()

	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("Release did not finish after the inode lock was dropped")
	}
	if n := modifiedChildren(oldDir); n != 0 {
		t.Fatalf("old parent still counts %v modified children", n)
	}
	if n := modifiedChildren(newDir); n != 0 {
		t.Fatalf("new parent still counts %v modified children", n)
	}
}
