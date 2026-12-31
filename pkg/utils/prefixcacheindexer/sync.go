/*
Copyright 2026 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package prefixcacheindexer

import (
	"sort"
	"time"
)

const (
	// pendingBucket groups accesses of one model and pod that are close in time.
	pendingBucket = 10 * time.Second
	// applyChunk bounds how many blocks one ApplyRemote lock hold covers.
	applyChunk = 1024
)

// PrefixUpdate reports that the blocks were routed to the pod around Seen.
type PrefixUpdate struct {
	Model  string
	Pod    string // namespace/name
	Seen   time.Time
	Hashes []uint64
}

// EvictionDuration is how long a pod keeps matching a block after its last access.
func EvictionDuration() time.Duration {
	return prefixCacheEvictionDuration
}

// Refresh hot prefixes at least once a minute, or sooner for short eviction windows.
func refreshInterval() time.Duration {
	return min(time.Minute, prefixCacheEvictionDuration/4)
}

type holder struct {
	model, pod string
}

// One order number per hash lets DrainUpdates reconstruct prefix order
// after independent shards have coalesced retries and refreshes.
type pendingHash struct {
	seen  int64
	order uint64
}

type pendingHashes map[uint64]pendingHash

// pendingUpdates holds what peers have not been told yet, apart from the blocks themselves, so
// local eviction cannot lose it. It is guarded by the shard's lock.
type pendingUpdates struct {
	holders map[holder]pendingHashes
	count   int
	limit   int

	// Half a shard of insertions is a heuristic for eviction on peers. Hits on
	// other blocks can age a shared ancestor out of a peer's LRU sooner.
	// The next access after refreshInterval() still triggers a refresh.
	insertions    int
	refreshBefore int64
}

// Keep grouping accesses within a batch, but don't round a new batch back to
// the previous one's timestamp. A peer treats equal timestamps as duplicates.
func (p *pendingUpdates) begin(now, firstSeen int64, blocks int) int64 {
	if p == nil {
		return 0
	}
	// Check every request, even mid-batch. A single large request can skip
	// past half a table and evict an ancestor before its next access.
	if p.insertions >= max(1, p.limit/2) || p.insertions+blocks > p.limit {
		// A peer may have published an ancestor since this batch started.
		// Refresh it too. queue coalesces hashes already pending locally.
		p.refreshBefore = max(p.refreshBefore, now)
		// The refresh also covers entries already in this batch, so start counting
		// again now. Otherwise every later request would get its own timestamp.
		p.insertions = 0
	}
	return max(firstSeen, p.refreshBefore, now-now%int64(pendingBucket))
}

func (p *pendingUpdates) wants(access podAccess, now int64) bool {
	return p != nil && (access.published < p.refreshBefore || now-access.published >= int64(refreshInterval()))
}

// Look up the holder once per shard, and only if it has updates to send.
func (p *pendingUpdates) group(model, pod string, hint int) pendingHashes {
	key := holder{model, pod}
	if group := p.holders[key]; group != nil {
		return group
	}
	if p.count >= p.limit {
		return nil
	}
	n := min(hint, p.limit-p.count)
	group := make(pendingHashes, n)
	p.holders[key] = group
	return group
}

// Coalesce before checking capacity. A retry must never overwrite a newer observation.
func (p *pendingUpdates) queue(group pendingHashes, hash uint64, seen int64, order uint64) bool {
	if group == nil {
		return false
	}
	if prev, ok := group[hash]; ok {
		if seen > prev.seen {
			prev.seen = seen
			group[hash] = prev
		}
		return true
	}
	if p.count >= p.limit {
		return false
	}
	group[hash] = pendingHash{seen: seen, order: order}
	p.count++
	return true
}

// EnableSync starts tracking local changes. Repeated calls preserve pending updates.
func (c *PrefixHashTable) EnableSync() {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	for i := range c.shards {
		s := &c.shards[i]
		if s.pending == nil {
			s.pending = &pendingUpdates{holders: make(map[holder]pendingHashes), limit: s.capacity}
		}
	}
}

// RefreshOnNextAccess lets active prefixes be published again when the
// transport is running out of history. Cold prefixes stay off the queue.
func (c *PrefixHashTable) RefreshOnNextAccess() {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	now := c.now().UnixNano()
	for i := range c.shards {
		if p := c.shards[i].pending; p != nil {
			p.refreshBefore = max(p.refreshBefore, now)
		}
	}
}

// Seed returns the hash seed. Only tables with the same seed and block size can share updates.
func (c *PrefixHashTable) Seed() uint64 {
	return c.seed
}

// DrainUpdates removes and returns the pending updates, oldest first. Hand them back with
// RestoreUpdates if they could not be published.
func (c *PrefixHashTable) DrainUpdates() []PrefixUpdate {
	c.syncMu.Lock()
	var drained []map[holder]pendingHashes
	for i := range c.shards {
		p := c.shards[i].pending
		if p == nil || p.count == 0 {
			continue
		}
		drained = append(drained, p.holders)
		p.holders = make(map[holder]pendingHashes)
		p.count = 0
	}
	c.firstSeen.Store(0)
	c.syncMu.Unlock()
	if len(drained) == 0 {
		return nil
	}
	// Group and restore chain order outside the locks used by routing.
	staleBefore := c.now().Add(-prefixCacheEvictionDuration).UnixNano()
	type bucket struct {
		holder
		seen int64
	}
	type orderedHash struct{ hash, order uint64 }
	groups := make(map[bucket][]orderedHash)
	for _, shard := range drained {
		for key, group := range shard {
			for hash, v := range group {
				if v.seen < staleBefore {
					continue
				}
				k := bucket{key, v.seen}
				groups[k] = append(groups[k], orderedHash{hash, v.order})
			}
		}
	}
	updates := make([]PrefixUpdate, 0, len(groups))
	for key, group := range groups {
		sort.Slice(group, func(i, j int) bool { return group[i].order < group[j].order })
		hashes := make([]uint64, len(group))
		for i, v := range group {
			hashes[i] = v.hash
		}
		updates = append(updates, PrefixUpdate{Model: key.model, Pod: key.pod, Seen: time.Unix(0, key.seen), Hashes: hashes})
	}
	sort.Slice(updates, func(i, j int) bool {
		a, b := updates[i], updates[j]
		if !a.Seen.Equal(b.Seen) {
			return a.Seen.Before(b.Seen)
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.Pod < b.Pod
	})
	return updates
}

// RestoreUpdates makes drained updates pending again. Updates over the limit are dropped; peers
// learn about those blocks on their next access.
func (c *PrefixHashTable) RestoreUpdates(updates []PrefixUpdate) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if c.shards[0].pending == nil {
		return
	}
	// Newest first, so that the oldest updates are the ones dropped.
	for i := len(updates) - 1; i >= 0; i-- {
		u := updates[i]
		seen := u.Seen.UnixNano()
		start := c.next.Add(uint64(len(u.Hashes))) - uint64(len(u.Hashes))
		for j, hash := range u.Hashes {
			s := &c.shards[c.shardID(hash)]
			group := s.pending.group(u.Model, u.Pod, 1)
			if s.pending.queue(group, hash, seen, start+uint64(j)) {
				continue
			}
			// Release only the discarded update's suppression marker.
			s.mu.Lock()
			block, _ := s.store.Get(hash)
			pods := block.modelToPods[u.Model]
			if access, ok := pods[u.Pod]; ok && access.published == seen {
				access.published = 0
				pods[u.Pod] = access
			}
			s.mu.Unlock()
		}
	}
}

// ApplyRemote merges an update from another gateway. It does not become a local change, and it
// refreshes only blocks for which it is news.
func (c *PrefixHashTable) ApplyRemote(u PrefixUpdate) {
	for start := 0; start < len(u.Hashes); start += applyChunk {
		c.applyRemoteChunk(u, u.Hashes[start:min(start+applyChunk, len(u.Hashes))])
	}
}

func (c *PrefixHashTable) applyRemoteChunk(u PrefixUpdate, hashes []uint64) {
	c.syncMu.RLock()
	defer c.syncMu.RUnlock()
	now := c.now().UnixNano()
	staleBefore := now - int64(prefixCacheEvictionDuration)
	// A peer whose clock runs ahead must not keep a pod matching for longer.
	seen := min(u.Seen.UnixNano(), now)
	if seen < staleBefore {
		return
	}
	pos := c.positions(hashes)
	defer positionPool.Put(pos)
	for i := range c.shards {
		indices := pos.forShard(i)
		if len(indices) == 0 {
			continue
		}
		s := &c.shards[i]
		s.mu.Lock()
		for _, idx := range indices {
			hash := hashes[idx]
			block, pods := s.blockPods(hash, u.Model, staleBefore)
			access, known := pods[u.Pod]
			access.published = max(access.published, seen)
			news := !known || seen > access.seen
			access.seen = max(access.seen, seen)
			pods[u.Pod] = access
			if news {
				s.store.Put(hash, block)
			}
		}
		s.mu.Unlock()
	}
}
