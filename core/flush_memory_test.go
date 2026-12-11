package core

import (
	"bytes"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jacobsa/fuse/fuseops"
	"github.com/tigrisdata/tigrisfs/core/cfg"
)

// One existing object, with range reads and whole-object writes.
type memoryPressureBackend struct {
	TestBackend
	mu     sync.Mutex
	object []byte
}

func (b *memoryPressureBackend) MultipartExpire(*MultipartExpireInput) (*MultipartExpireOutput, error) {
	return &MultipartExpireOutput{}, nil
}

func (b *memoryPressureBackend) GetBlob(p *GetBlobInput) (*GetBlobOutput, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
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

func TestWriterMakesProgressWhenFlushNeedsMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
		defer fs.Shutdown()
		root := fs.getInodeOrDie(fuseops.RootInodeID)
		inode, fh, err := root.Create("file")
		if err != nil {
			t.Fatal(err)
		}
		defer fh.Release()
		// Model an existing four-byte object with no cached contents.
		inode.mu.Lock()
		inode.Attributes.Size, inode.knownSize = 4, 4
		inode.SetCacheState(ST_CACHED)
		inode.mu.Unlock()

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
			fs.flusherCond.Broadcast()
			t.Fatal("allocator slept through a flush completion with an evictable buffer")
		}
	})
}
