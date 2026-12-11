package core

import (
	"bytes"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jacobsa/fuse/fuseops"
	"github.com/tigrisdata/tigrisfs/core/cfg"
)

// One existing object, with range reads and whole-object writes.
type memoryPressureBackend struct {
	TestBackend
	mu        sync.Mutex
	object    []byte
	allowRead <-chan struct{}
	reads     int
}

func (b *memoryPressureBackend) MultipartExpire(*MultipartExpireInput) (*MultipartExpireOutput, error) {
	return &MultipartExpireOutput{}, nil
}

func (b *memoryPressureBackend) GetBlob(p *GetBlobInput) (*GetBlobOutput, error) {
	if b.allowRead != nil {
		<-b.allowRead
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reads++
	return &GetBlobOutput{Body: io.NopCloser(bytes.NewReader(b.object[p.Start : p.Start+p.Count]))}, nil
}

func (b *memoryPressureBackend) PutBlob(p *PutBlobInput) (*PutBlobOutput, error) {
	data, err := io.ReadAll(p.Body)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.object = data
	b.mu.Unlock()
	return &PutBlobOutput{}, nil
}

func newPressureFile(t *testing.T) (*memoryPressureBackend, *Inode, *FileHandle) {
	t.Helper()
	backend := &memoryPressureBackend{object: []byte("abcd")}
	flags := cfg.DefaultFlags()
	flags.MemoryLimit = 2
	flags.UsePatch = false
	flags.RetryInterval = time.Hour
	flags.StatsInterval = 0
	fs, err := newGoofys(t.Context(), "bucket", flags, func(string, *cfg.FlagStorage) (StorageBackend, error) {
		return backend, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	root := fs.getInodeOrDie(fuseops.RootInodeID)
	inode, fh, err := root.Create("file")
	if err != nil {
		t.Fatal(err)
	}
	// Model an existing four-byte object with no cached contents.
	inode.mu.Lock()
	inode.Attributes.Size, inode.knownSize = 4, 4
	inode.SetCacheState(ST_CACHED)
	inode.mu.Unlock()

	return backend, inode, fh
}

func TestWriterMakesProgressWhenFlushNeedsMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend, inode, fh := newPressureFile(t)
		defer inode.fs.Shutdown()
		defer fh.Release()
		if err := fh.WriteFile(0, []byte("XY"), true); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		// The dirty prefix holds the entire budget. To admit this write,
		// the flusher must first read the uncached suffix and upload XYcd.
		written := make(chan error, 1)
		go func() { written <- fh.WriteFile(2, []byte("Z"), true) }()
		select {
		case err := <-written:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("write stalled while the flush needed read-modify-write memory")
		}
		backend.mu.Lock()
		intermediate := string(backend.object)
		backend.mu.Unlock()
		if intermediate != "XYcd" {
			t.Fatalf("object when the blocked write resumed = %q, want XYcd", intermediate)
		}
		if err := inode.SyncFile(); err != nil {
			t.Fatal(err)
		}
		backend.mu.Lock()
		defer backend.mu.Unlock()
		if got := string(backend.object); got != "XYZd" {
			t.Fatalf("stored object = %q, want XYZd", got)
		}
	})
}

// A flush can complete while a previous request is still pending. Its wakeup
// must reach a blocked allocator even if the flusher already has work queued.
func TestMemoryWaiterSeesCoalescedFlushCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fs := &Goofys{flags: cfg.DefaultFlags()}
		fs.flusherCond = sync.NewCond(&fs.flusherMu)
		fs.bufferPool = &BufferPool{cur: 1, max: 1, FreeSomeCleanBuffers: fs.FreeSomeCleanBuffers}
		inode := NewInode(fs, nil, "file")
		dirty := fs.inodeQueue.Add(1)
		reserved := make(chan error, 1)
		go func() { reserved <- fs.bufferPool.Use(1, false) }()
		synctest.Wait()

		// Publish the cleaned byte and the only completion notification.
		inode.mu.Lock()
		inode.buffers.Add(0, []byte{'x'}, BUF_CLEAN, false)
		inode.mu.Unlock()
		fs.inodeQueue.Delete(dirty)
		fs.WakeupFlusher()
		synctest.Wait()
		select {
		case err := <-reserved:
			if err != nil {
				t.Fatal(err)
			}
		default:
			// Release the goroutine on the failing implementation.
			fs.WakeupFlusher()
			t.Fatal("allocator slept through a flush completion with an evictable buffer")
		}
	})
}

func TestFlushCanUseReadAlreadyWaitingForMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend, inode, fh := newPressureFile(t)
		defer inode.fs.Shutdown()
		defer fh.Release()
		if err := fh.WriteFile(0, []byte("XY"), true); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		// This foreground read publishes the missing suffix as loading before
		// its reservation puts the cache under pressure and starts the flush.
		done := make(chan error, 1)
		go func() {
			data, _, err := fh.ReadFile(2, 2)
			if err == nil && string(bytes.Join(data, nil)) != "cd" {
				err = fmt.Errorf("read %q, want cd", data)
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("flush and foreground read waited on each other")
		}
		if err := inode.SyncFile(); err != nil {
			t.Fatal(err)
		}
		backend.mu.Lock()
		defer backend.mu.Unlock()
		if backend.reads != 1 {
			t.Fatalf("shared suffix fetched %d times, want 1", backend.reads)
		}
		if got := string(backend.object); got != "XYcd" {
			t.Fatalf("stored object = %q, want XYcd", got)
		}
	})
}

func TestShutdownReleasesMemoryWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fs := &Goofys{flags: cfg.DefaultFlags(), shutdownCh: make(chan struct{})}
		fs.flusherCond = sync.NewCond(&fs.flusherMu)
		fs.bufferPool = &BufferPool{cur: 1, max: 1, FreeSomeCleanBuffers: fs.FreeSomeCleanBuffers}
		dirty := fs.inodeQueue.Add(1)
		done := make(chan error, 1)
		go func() { done <- fs.bufferPool.Use(1, false) }()
		synctest.Wait()
		fs.Shutdown()
		synctest.Wait()
		select {
		case err := <-done:
			if err == nil || fs.bufferPool.cur != 1 {
				t.Fatalf("shutdown reservation: err=%v, pool usage=%d", err, fs.bufferPool.cur)
			}
		default:
			fs.inodeQueue.Delete(dirty)
			fs.WakeupFlusher()
			t.Fatal("allocator went back to sleep after shutdown")
		}
	})
}

func TestAllocationWaitsForReservedReadToUnpin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend, inode, fh := newPressureFile(t)
		defer inode.fs.Shutdown()
		defer fh.Release()
		allowRead := make(chan struct{})
		backend.allowRead = allowRead

		// A read-ahead request owns the entire budget. There are no dirty
		// inodes, but this already-admitted read can still release its pin.
		inode.mu.Lock()
		err := inode.loadFromServer([]Range{{Start: 2, End: 4}}, 0, false)
		inode.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		reserved := make(chan error, 1)
		go func() { reserved <- inode.fs.bufferPool.Use(1, false) }()
		synctest.Wait()
		select {
		case err := <-reserved:
			close(allowRead)
			t.Fatalf("reservation returned before the backend read finished: %v", err)
		default:
		}
		close(allowRead)
		select {
		case err := <-reserved:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("allocator missed the read releasing its pin")
		}
	})
}

type observeEviction struct {
	BufferListHelpers
	onEvict func()
}

func (h observeEviction) UnqueueCleanBuffer(buf *FileBuffer) {
	h.onEvict()
	h.BufferListHelpers.UnqueueCleanBuffer(buf)
}

func TestCleanEvictionDoesNotRequestDirtyFlush(t *testing.T) {
	fs := &Goofys{flags: cfg.DefaultFlags()}
	fs.flusherCond = sync.NewCond(&fs.flusherMu)
	fs.bufferPool = &BufferPool{cur: 1, max: 1, FreeSomeCleanBuffers: fs.FreeSomeCleanBuffers}
	inode := NewInode(fs, nil, "file")
	inode.buffers.Add(0, []byte{'x'}, BUF_CLEAN, false)
	var evicted bool
	inode.buffers.helpers = observeEviction{inode.buffers.helpers, func() {
		evicted = true
		if atomic.LoadInt32(&fs.wantFree) != 0 {
			t.Error("flusher saw write pressure while clean eviction could satisfy the reservation")
		}
	}}
	if err := fs.bufferPool.Use(1, false); err != nil {
		t.Fatal(err)
	}
	if !evicted {
		t.Fatal("expected to reclaim the clean byte")
	}
}
