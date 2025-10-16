package bash

import (
	"sync"
	"sync/atomic"

	"github.com/petermattis/goid"
)

type RMutex struct {
	base  sync.Mutex
	owner int64
	depth int32
	_     [0]byte
}

func (m *RMutex) Lock() {
	gid := goid.Get()

	if atomic.LoadInt64(&m.owner) == gid {
		atomic.AddInt32(&m.depth, 1)
		return
	}

	m.base.Lock()
	atomic.StoreInt64(&m.owner, gid)
	atomic.StoreInt32(&m.depth, 1)
}

func (m *RMutex) Unlock() {
	gid := goid.Get()
	if atomic.LoadInt64(&m.owner) != gid {
		panic("rmutex: unlock by non-owner goroutine")
	}
	if atomic.AddInt32(&m.depth, -1) == 0 {
		atomic.StoreInt64(&m.owner, 0)
		m.base.Unlock()
	}
}
