package life

import (
	"sync"
	"sync/atomic"
)

const shardCount = uint64(512)

// WorkerMap is a thread-safe map implementation that uses sharding to reduce lock contention.
// It divides the map into multiple shards, each protected by its own RWMutex.
// This allows for better concurrent access compared to a single map protected by a single lock.
type WorkerMap struct {
	shards []*mapShared
}

type options struct {
	shardCount uint64
}

type Option func(*options)

func WithShardCount(shardCount uint64) Option {
	return func(o *options) {
		o.shardCount = shardCount
	}
}

func NewWorkerMap(opts ...Option) *WorkerMap {
	opt := &options{}
	for _, o := range opts {
		o(opt)
	}

	if opt.shardCount == 0 {
		opt.shardCount = shardCount
	}

	m := &WorkerMap{
		shards: make([]*mapShared, opt.shardCount),
	}
	for i := range opt.shardCount {
		m.shards[i] = newMapShared()
	}

	return m
}

func (m WorkerMap) Set(key int64, value *Worker) (old *Worker) {
	shard := m.getShard(key)

	return shard.loadAndStore(key, value)
}

func (m WorkerMap) Get(key int64) *Worker {
	return m.getShard(key).get(key)
}

func (m WorkerMap) SimilarCount() int {
	count := 0
	for i := range m.shards {
		count += int(m.shards[i].similarCount())
	}

	return count
}

func (m WorkerMap) Remove(key int64) {
	m.getShard(key).delete(key)
}

func (m WorkerMap) removeWorker(w *Worker) {
	shard := m.getShard(w.ID())
	if shard.workers.CompareAndDelete(w.ID(), w) {
		shard.count.Add(-1)
	}
}

// Counts are only a capacity hint. Workers may finish during a snapshot.
func (m WorkerMap) snapshot() []*Worker {
	workers := make([]*Worker, 0, m.SimilarCount())
	for _, shard := range m.shards {
		shard.workers.Range(func(_, v any) bool {
			workers = append(workers, v.(*Worker))
			return true
		})
	}
	return workers
}

func (m WorkerMap) getShard(key int64) *mapShared {
	return m.shards[wyhash(key)%uint64(len(m.shards))]
}

// wyhash generates a 64-bit hash for the given 64-bit key using wyhash algorithm.
func wyhash(key int64) uint64 {
	x := uint64(key)
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	x *= 0xc4ceb9fe1a85ec53
	x ^= x >> 33

	return x
}

type mapShared struct {
	workers *sync.Map
	count   atomic.Int64
}

func newMapShared() *mapShared {
	return &mapShared{
		workers: &sync.Map{},
	}
}

func (s *mapShared) get(key int64) *Worker {
	if val, ok := s.workers.Load(key); ok {
		return val.(*Worker)
	}

	return nil
}

func (s *mapShared) loadAndStore(key int64, value *Worker) (old *Worker) {
	if val, ok := s.workers.LoadOrStore(key, value); ok {
		old = val.(*Worker)

		s.workers.Store(key, value)
	} else {
		s.count.Add(1)
	}

	return old
}

func (s *mapShared) delete(key int64) {
	if _, ok := s.workers.LoadAndDelete(key); ok {
		s.count.Add(-1)
	}
}

func (s *mapShared) similarCount() int64 {
	return s.count.Load()
}
