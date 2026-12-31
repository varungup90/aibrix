/*
Copyright 2024 The Aibrix Team.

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
	"encoding/binary"
	"math/rand"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/vllm-project/aibrix/pkg/utils"
	lrustore "github.com/vllm-project/aibrix/pkg/utils/lrustore"
	"k8s.io/klog/v2"
)

const (
	defaultPrefixCacheBlockNumber            = 200000
	defaultPrefixCacheBlockSize              = 4
	defaultPrefixCacheEvictionInternalInSec  = 1  // 1 second
	defaultPrefixCacheEvictionDurationInMins = 20 // 20 minutes
	defaultPrefixCacheHashSeed               = uint64(0)
	envPrefixCacheHashSeed                   = "AIBRIX_PREFIX_CACHE_HASH_SEED"
	envPrefixCacheSyncEnabled                = "AIBRIX_PREFIX_CACHE_SYNC_ENABLED"
)

var (
	prefixCacheBlockNumber      = utils.LoadEnvInt("AIBRIX_PREFIX_CACHE_BLOCK_NUMBER", defaultPrefixCacheBlockNumber)
	prefixCacheBlockSize        = utils.LoadEnvInt("AIBRIX_PREFIX_CACHE_BLOCK_SIZE", defaultPrefixCacheBlockSize)
	prefixCacheEvictionInterval = time.Duration(utils.LoadEnvInt("AIBRIX_PREFIX_CACHE_EVICTION_INTERVAL_SECONDS", defaultPrefixCacheEvictionInternalInSec)) * time.Second
	prefixCacheEvictionDuration = time.Duration(utils.LoadEnvInt("AIBRIX_PREFIX_CACHE_EVICTION_DURATION_MINS", defaultPrefixCacheEvictionDurationInMins)) * time.Minute
)

var (
	sharedOnce     sync.Once
	sharedInstance *PrefixHashTable
)

func GetSharedPrefixHashTable() *PrefixHashTable {
	sharedOnce.Do(func() {
		sharedInstance = NewPrefixHashTable()
	})
	return sharedInstance
}

const (
	hashShardCount    = 8
	minBlocksPerShard = 1024
)

type PrefixHashTable struct {
	seed   uint64
	shards []prefixShard
	// Rotate the first write so concurrent updates of the same chain spread out.
	next atomic.Uint64
	// A drain must not split a local update across two sync periods. Writers
	// share this lock and take only one shard lock at a time.
	syncMu    sync.RWMutex
	firstSeen atomic.Int64
	now       func() time.Time
}

type prefixShard struct {
	mu       sync.RWMutex
	store    lrustore.Store[uint64, Block]
	capacity int
	pending  *pendingUpdates
}

// Group positions without changing the hash slice retained by the router.
// Positions in each shard stay in chain order. The same buffer can also
// hold scores by depth once the lookup has finished.
type hashPositions struct {
	offsets [hashShardCount + 1]int
	indices []int
}

var positionPool = sync.Pool{New: func() any { return new(hashPositions) }}

func (c *PrefixHashTable) shardID(hash uint64) int {
	return int(hash) & (len(c.shards) - 1)
}

func (c *PrefixHashTable) positions(hashes []uint64) *hashPositions {
	p := positionPool.Get().(*hashPositions)
	if cap(p.indices) < len(hashes) {
		p.indices = make([]int, len(hashes))
	}
	p.indices = p.indices[:len(hashes)]
	clear(p.offsets[:])
	for _, h := range hashes {
		p.offsets[c.shardID(h)+1]++
	}
	for i := range c.shards {
		p.offsets[i+1] += p.offsets[i]
	}
	next := p.offsets
	for i, h := range hashes {
		shard := c.shardID(h)
		p.indices[next[shard]] = i
		next[shard]++
	}
	return p
}

func (p *hashPositions) forShard(i int) []int { return p.indices[p.offsets[i]:p.offsets[i+1]] }

type Block struct {
	modelToPods map[string]map[string]podAccess // model_name: map[pod_key]access, pod_key is namespace/name
}

// podAccess holds times in Unix nanoseconds.
type podAccess struct {
	seen int64 // last time the block was routed to the pod
	// published is the newest access queued locally or received from a peer.
	published int64
}

func randomPrefixCacheHashSeed() uint64 {
	return rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()
}

// SyncEnabled controls both the gateway sync worker and the shared hash seed.
func SyncEnabled() bool {
	return utils.LoadEnvBool(envPrefixCacheSyncEnabled, false)
}

func prefixCacheHashSeed(syncEnabled bool) uint64 {
	seedStr, ok := utils.LookupEnv(envPrefixCacheHashSeed)
	if ok && seedStr != "" {
		seed, err := strconv.ParseUint(seedStr, 10, 64)
		if err != nil {
			if syncEnabled {
				klog.Warningf("invalid %s=%q with prefix cache sync enabled, using default %d: %v",
					envPrefixCacheHashSeed, seedStr, defaultPrefixCacheHashSeed, err)
				return defaultPrefixCacheHashSeed
			}
			klog.Warningf("invalid %s=%q, using random seed: %v", envPrefixCacheHashSeed, seedStr, err)
			return randomPrefixCacheHashSeed()
		}
		return seed
	}

	if syncEnabled {
		return defaultPrefixCacheHashSeed
	}
	return randomPrefixCacheHashSeed()
}

func NewPrefixHashTable() *PrefixHashTable {
	syncEnabled := SyncEnabled()
	seed := prefixCacheHashSeed(syncEnabled)
	// Avoid fragmenting small caches into tiny LRUs. Shard counts must be
	// powers of two, and the distributed capacities sum to the configured limit.
	n := hashShardCount
	if prefixCacheBlockNumber < hashShardCount*minBlocksPerShard {
		n = 1
	}
	klog.InfoS("prefix_cache_hash_table_configurations",
		"shards", n,
		"prefix_cache_hash_seed", seed,
		"prefix_cache_sync_enabled", syncEnabled,
		"prefix_cache_block_number", prefixCacheBlockNumber,
		"prefix_cache_block_size", prefixCacheBlockSize,
		"prefix_cache_block_eviction_interval_seconds", prefixCacheEvictionInterval,
		"prefix_cache_block_eviction_duration_minutes", prefixCacheEvictionDuration)
	c := &PrefixHashTable{seed: seed, now: time.Now, shards: make([]prefixShard, n)}
	for i := range c.shards {
		shard := &c.shards[i]
		shard.capacity = prefixCacheBlockNumber / n
		if i < prefixCacheBlockNumber%n {
			shard.capacity++
		}
		shard.store = lrustore.NewLRUStore[uint64, Block](shard.capacity, prefixCacheEvictionDuration, prefixCacheEvictionInterval, time.Now)
	}
	return c
}

// MatchPrefix matches the input token prefix's if already cached
// returns map[podkey]%prefixmatch along with all prefix hashes. readyPods and the
// returned map use the same pod keys that AddPrefix stored, namespace/name
// (utils.GeneratePodKey), so same-named pods in different namespaces stay apart.
// readyPods may be a shared read-only map (such as PodArray.KeySet) and must not
// be modified.
func (c *PrefixHashTable) MatchPrefix(tokens []byte, model string, readyPods map[string]struct{}) (map[string]int, []uint64) {
	prefixHashes := getPrefixHashes(c.seed, "", tokens)
	return c.seqSearchPrefix(prefixHashes, model, readyPods, nil)
}

// MatchPrefixScored is MatchPrefix for a request with a cache_salt ("" for none), with the
// percentage of a match chosen by percent, from the number of blocks matched (1 to the number of
// complete blocks). The returned hashes carry the salt, so adding them to a pod makes it match
// only requests with the same salt. percent is called once per matched depth, in increasing order.
// A nil percent scores by the share of blocks matched.
func (c *PrefixHashTable) MatchPrefixScored(tokens []byte, model, cacheSalt string, readyPods map[string]struct{}, percent func(depth int) int) (map[string]int, []uint64) {
	prefixHashes := getPrefixHashes(c.seed, cacheSalt, tokens)
	return c.seqSearchPrefix(prefixHashes, model, readyPods, percent)
}

// BlockSize returns the number of token bytes hashed into one block (AIBRIX_PREFIX_CACHE_BLOCK_SIZE).
// An incomplete trailing block is not hashed.
func BlockSize() int {
	return prefixCacheBlockSize
}

type prefixMatch struct {
	pod   string
	depth int
}

// Only fresh, ready holders of the first block can match. Walk the smaller
// set and leave the caller's ready set untouched.
func firstMatches(dst []prefixMatch, holders map[string]podAccess, ready map[string]struct{}, staleBefore int64, depth int) []prefixMatch {
	if len(holders) < len(ready) {
		for pod, access := range holders {
			if _, ok := ready[pod]; ok && access.seen >= staleBefore {
				dst = append(dst, prefixMatch{pod, depth})
			}
		}
	} else {
		for pod := range ready {
			if access, ok := holders[pod]; ok && access.seen >= staleBefore {
				dst = append(dst, prefixMatch{pod, depth})
			}
		}
	}
	return dst
}

// A missing block caps the match at its original position, regardless of
// which shard we visit first. Retire a candidate for this shard by moving
// it to the end. Another shard can still find an earlier gap.
func (s *prefixShard) limitMatches(hashes []uint64, indices []int, model string, staleBefore int64, active []prefixMatch) {
	for _, idx := range indices {
		if len(active) == 0 {
			return
		}
		block, _ := s.store.Get(hashes[idx])
		holders := block.modelToPods[model]
		for i := 0; i < len(active); {
			candidate := &active[i]
			if idx < candidate.depth {
				if access, ok := holders[candidate.pod]; ok && access.seen >= staleBefore {
					i++
					continue
				}
				candidate.depth = idx
			}
			last := len(active) - 1
			active[i], active[last] = active[last], active[i]
			active = active[:last]
		}
	}
}

func (c *PrefixHashTable) seqSearchPrefix(prefixHashes []uint64, model string, readyPods map[string]struct{}, percent func(depth int) int) (map[string]int, []uint64) {
	matches := make(map[string]int)
	if len(prefixHashes) == 0 || len(readyPods) == 0 {
		return matches, prefixHashes
	}
	pos := c.positions(prefixHashes)
	defer positionPool.Put(pos)
	staleBefore := c.now().Add(-prefixCacheEvictionDuration).UnixNano()
	candidates := make([]prefixMatch, 0, 8)
	first := c.shardID(prefixHashes[0])
	for j := range c.shards {
		i := (first + j) % len(c.shards)
		indices := pos.forShard(i)
		if len(indices) == 0 {
			continue
		}
		shard := &c.shards[i]
		shard.mu.RLock()
		if j == 0 {
			block, _ := shard.store.Get(prefixHashes[0])
			candidates = firstMatches(candidates, block.modelToPods[model], readyPods, staleBefore, len(prefixHashes))
			indices = indices[1:]
		}
		shard.limitMatches(prefixHashes, indices, model, staleBefore, candidates)
		shard.mu.RUnlock()
		if len(candidates) == 0 {
			return matches, prefixHashes
		}
	}

	// Media scorers accumulate weights in chain order. Reuse the positions
	// buffer so all pods with the same depth get the same score.
	scored := 0
	for _, candidate := range candidates {
		depth := candidate.depth
		if percent == nil {
			matches[candidate.pod] = max(1, depth*100/len(prefixHashes))
			continue
		}
		for scored < depth {
			pos.indices[scored] = max(1, percent(scored+1))
			scored++
		}
		matches[candidate.pod] = pos.indices[depth-1]
	}
	return matches, prefixHashes
}

// AddPrefix records the prefix on the pod identified by namespace/name.
func (c *PrefixHashTable) AddPrefix(prefixHashes []uint64, model, pod string) {
	if len(prefixHashes) == 0 {
		return
	}
	pos := c.positions(prefixHashes)
	defer positionPool.Put(pos)
	c.syncMu.RLock()
	defer c.syncMu.RUnlock()
	// An odd stride visits every starting shard even for fixed-size prompts.
	stride := uint64(len(prefixHashes)) | 1
	start := c.next.Add(stride) - stride
	now := c.now().UnixNano()
	if c.shards[0].pending != nil && c.firstSeen.Load() == 0 {
		c.firstSeen.CompareAndSwap(0, now)
	}
	firstSeen := c.firstSeen.Load()
	first := c.shardID(start)
	for j := range c.shards {
		i := (first + j) % len(c.shards)
		indices := pos.forShard(i)
		if len(indices) == 0 {
			continue
		}
		shard := &c.shards[i]
		shard.mu.Lock()
		shard.addPrefix(prefixHashes, indices, model, pod, now, firstSeen, start)
		shard.mu.Unlock()
	}
}

func (s *prefixShard) addPrefix(hashes []uint64, indices []int, model, pod string, now, firstSeen int64, start uint64) {
	staleBefore := now - int64(prefixCacheEvictionDuration)
	seen := s.pending.begin(now, firstSeen, len(indices))
	var group pendingHashes
	for j, idx := range indices {
		hash := hashes[idx]
		block, pods := s.blockPods(hash, model, staleBefore)
		access := pods[pod]
		access.seen = max(access.seen, now)
		if s.pending.wants(access, now) {
			if group == nil {
				group = s.pending.group(model, pod, len(indices)-j)
			}
			if s.pending.queue(group, hash, seen, start+uint64(idx)) {
				access.published = max(access.published, seen)
			}
		}
		pods[pod] = access
		s.store.Put(hash, block)
	}
}

// blockPods returns the block, new if it is not cached, and its pods for model without the ones
// last routed before staleBefore. Each Put refreshes the whole block, so a block that stays hot
// would otherwise keep every pod it was ever routed to. The caller holds the write lock.
func (s *prefixShard) blockPods(prefixHash uint64, model string, staleBefore int64) (Block, map[string]podAccess) {
	block, ok := s.store.Get(prefixHash)
	if !ok {
		if s.pending != nil {
			s.pending.insertions++
		}
		block = Block{modelToPods: make(map[string]map[string]podAccess, 1)}
	}
	pods, ok := block.modelToPods[model]
	if !ok {
		pods = make(map[string]podAccess, 1)
		block.modelToPods[model] = pods
		return block, pods
	}
	for pod, access := range pods {
		if access.seen < staleBefore {
			delete(pods, pod)
		}
	}
	return block, pods
}

// getPrefixHashes returns the chained hashes of the complete blocks of tokens. Engines share no
// KV blocks between requests with different cache_salts, so a salt starts a chain of its own and
// no block of it equals a block of another salt or of none. Without a salt the hashes depend on
// the seed and tokens alone, which gateway replicas that sync their tables rely on.
func getPrefixHashes(seed uint64, cacheSalt string, tokens []byte) []uint64 {
	numBlocks := len(tokens) / prefixCacheBlockSize
	prefixHashes := make([]uint64, 0, numBlocks)
	digest := xxhash.NewWithSeed(seed)

	// Use seed as the initial parent hash (equivalent to NONE_HASH in Python)
	parentHash := seed
	if cacheSalt != "" {
		_, _ = digest.WriteString(cacheSalt)
		parentHash = digest.Sum64()
	}

	var parentHashBytes [8]byte

	for i := 0; i < len(tokens); i += prefixCacheBlockSize {
		end := i + prefixCacheBlockSize
		if end > len(tokens) {
			// Don't hash incomplete blocks
			break
		}

		// Reset digest for new block
		digest.ResetWithSeed(seed)

		// Write parent hash first (as 8 bytes)
		binary.LittleEndian.PutUint64(parentHashBytes[:], parentHash)
		_, _ = digest.Write(parentHashBytes[:])

		// Write current block tokens
		_, _ = digest.Write(tokens[i:end])

		// Compute hash for this block
		currentHash := digest.Sum64()
		prefixHashes = append(prefixHashes, currentHash)

		// Update parent hash for next iteration
		parentHash = currentHash
	}
	return prefixHashes
}

// GetPrefixHashes returns the prefix hashes of tokens for a request without a cache_salt.
func (c *PrefixHashTable) GetPrefixHashes(tokens []byte) []uint64 {
	return getPrefixHashes(c.seed, "", tokens)
}

// Len returns the number of cached prefix blocks.
func (c *PrefixHashTable) Len() int {
	total := 0
	for i := range c.shards {
		total += c.shards[i].store.Len()
	}
	return total
}
