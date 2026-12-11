// Copyright 2015 - 2017 Ka-Hing Cheung
// Copyright 2021 Yandex LLC
// Copyright 2024 Tigris Data, Inc.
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
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/shirou/gopsutil/mem"
	"github.com/tigrisdata/tigrisfs/log"
)

var bufferLog = log.GetLogger("buffer")

// BufferPool tracks memory used by cache buffers
type BufferPool struct {
	mu sync.Mutex

	//curDirtyID uint64

	cur   int64
	max   int64
	limit int64
	//cgroupLimit uint64

	requested  uint64
	gcPrev     uint64
	gcInterval uint64

	// Reclaim immediately available buffers for reservations that may exceed
	// the limit. A flush cannot wait for its own I/O to free memory.
	evictCleanBuffers    func(size int64) int64
	FreeSomeCleanBuffers func(size int64) (int64, bool)
}

func NewBufferPool(limit int64, gcInterval uint64) *BufferPool {
	maxMem, _ := getCgroupAvailableMem()
	m, err := mem.VirtualMemory()
	if err != nil {
		panic(err)
	}
	if maxMem > 0 {
		// divide cgroup limit by 2 by default
		maxMem = maxMem / 2
	}
	if maxMem <= 0 || maxMem > m.Available {
		maxMem = m.Available
	}
	if limit > int64(maxMem) {
		limit = int64(maxMem)
	}

	pool := BufferPool{
		limit:      limit,
		max:        limit,
		gcInterval: gcInterval,
	}

	return &pool
}

func (pool *BufferPool) recomputeBufferLimit() {
	usedMem := atomic.LoadInt64(&pool.cur)

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	mainLog.Debugf("limit: %v MB, buffers: %v MB, metadata: %v MB, system: %v MB",
		pool.limit>>20, usedMem>>20, (ms.Alloc-uint64(usedMem))>>20, ms.Sys>>20)
}

func (pool *BufferPool) Use(size int64, ignoreMemoryLimit bool) (err error) {
	if size <= 0 {
		atomic.AddInt64(&pool.cur, size)
	} else {
		pool.mu.Lock()
		err = pool.UseUnlocked(size, ignoreMemoryLimit)
		pool.mu.Unlock()
	}
	return
}

func (pool *BufferPool) UseUnlocked(size int64, ignoreMemoryLimit bool) error {
	return pool.useUnlocked(size, func() bool { return ignoreMemoryLimit }, pool.FreeSomeCleanBuffers)
}

func (pool *BufferPool) useUnlocked(size int64, mayExceedLimit func() bool, reclaim func(int64) (int64, bool)) error {
	if size > 0 {
		req := atomic.AddUint64(&pool.requested, uint64(size))
		prev := atomic.LoadUint64(&pool.gcPrev)
		if pool.gcInterval > 0 && (req-prev) >= pool.gcInterval {
			debug.FreeOSMemory()
			pool.recomputeBufferLimit()
			atomic.StoreUint64(&pool.gcPrev, req)
		}
	}

	newSize := atomic.AddInt64(&pool.cur, size)

	if size > 0 && newSize > pool.max {
		if mayExceedLimit() && pool.evictCleanBuffers != nil {
			pool.evictCleanBuffers(newSize - pool.max)
			return nil
		}
		// Try to free clean buffers, then flush dirty buffers
		freed, canFreeMoreAsync := reclaim(newSize - pool.max)
		bufferLog.Debugf("Freed %v, now: %v/%v", freed, newSize, pool.max)
		for atomic.LoadInt64(&pool.cur) > pool.max && canFreeMoreAsync && !mayExceedLimit() {
			freed, canFreeMoreAsync = reclaim(atomic.LoadInt64(&pool.cur) - pool.max)
			bufferLog.Debugf("Freed %v, now: %v/%v", freed, atomic.LoadInt64(&pool.cur), pool.max)
		}
		if atomic.LoadInt64(&pool.cur) > pool.max && !mayExceedLimit() {
			debug.FreeOSMemory()
			pool.recomputeBufferLimit()
			if atomic.LoadInt64(&pool.cur) > pool.max {
				// we can't free anything else asynchronously, and we've made attempts to
				// free memory AND correct our limits, yet we still can't allocate.
				// it's likely that we are simply asking for too much
				atomic.AddInt64(&pool.cur, -size)
				mainLog.Errorf("Unable to allocate %d bytes, used %d bytes, limit is %d bytes", size, atomic.LoadInt64(&pool.cur), pool.max)
				return syscall.ENOMEM
			}
		}
	}

	return nil
}
