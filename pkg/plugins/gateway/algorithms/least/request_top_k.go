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

package least

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"sort"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/vllm-project/aibrix/pkg/cache"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/routeutil"
	"github.com/vllm-project/aibrix/pkg/types"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const RouterLeastRequestTopK types.RoutingAlgorithm = "least-request-top-k"

// RouterLeastRequest is a deprecated alias for RouterLeastRequestTopK. The standalone
// least-request router always picked the single global minimum, so gateway replicas reading the
// same Redis-backed counter at the same moment all picked the same pod (see
// leastRequestTopKCandidates). The name stays registered so existing routing-strategy headers,
// config profiles and fallback settings keep working, but it resolves to least-request-top-k.
const RouterLeastRequest types.RoutingAlgorithm = "least-request"

// leastRequestTopKCandidates (K) bounds the eligible set by rank. Plain least-request always picks
// the single global minimum, so gateway replicas that read the same Redis-backed counter at the
// same moment all pick the same pod: the counter increment is fire-and-forget (see
// sumLiveRunningRequests in cache_running_requests.go), so none sees the others' picks in
// time. A uniform pick among the K least-loaded spreads that burst; K should be at least the
// number of gateway replicas deciding concurrently. Tuning notes are in ENV_VARS.md.
var leastRequestTopKCandidates = utils.LoadEnvInt("AIBRIX_ROUTING_LEAST_REQUEST_TOP_K", 5)

// leastRequestTopKEpsilon bounds the eligible set by closeness to the minimum: a pod also has to
// be within this many requests of the least-loaded pod. Rank alone can't tell a clustered fleet
// from a skewed one (one idle pod, the rest far busier), where padding the set to K would route
// to materially worse pods. The two bounds combine as an AND. The default is a starting point, not
// a validated one; it depends on the deployment's typical running-request count.
var leastRequestTopKEpsilon = utils.LoadEnvInt("AIBRIX_ROUTING_LEAST_REQUEST_TOP_K_EPSILON", 4)

const (
	leastRequestTopKRampWindowEnv     = "AIBRIX_ROUTING_LEAST_REQUEST_TOP_K_RAMP_WINDOW"
	leastRequestTopKRampWindowDefault = 300 * time.Second
)

// leastRequestTopKRampWindow is how long a newly routable pod's ramp penalty (see
// applyRampAdjustment) takes to decay to 0. A pod with no routing history reads as count 0, so
// when the rest of the fleet is well above epsilon it becomes the sole eligible candidate and
// absorbs every decision before it has warmed up (seen in production: 6 requests in 350ms to a new
// pod whose engine never reported running any). The window runs from when this gateway first saw
// the pod routable (see readySince in pod.go). On by default; 0 disables it.
var leastRequestTopKRampWindow = loadLeastRequestTopKRampWindow()

// loadLeastRequestTopKRampWindow reads leastRequestTopKRampWindowEnv. utils.LoadEnvDuration
// rejects non-positive values and falls back to the (positive) default, so an explicit "0" has to
// be handled here for it to be an off switch.
func loadLeastRequestTopKRampWindow() time.Duration {
	if d, err := time.ParseDuration(os.Getenv(leastRequestTopKRampWindowEnv)); err == nil && d == 0 {
		klog.Infof("set %s: 0, ramp penalty disabled", leastRequestTopKRampWindowEnv)
		return 0
	}
	return utils.LoadEnvDuration(leastRequestTopKRampWindowEnv, leastRequestTopKRampWindowDefault)
}

// LeastRequestTopKRouter picks uniformly at random among the ready pods that are both among the K
// least-loaded and within leastRequestTopKEpsilon of the minimum, instead of always the minimum.
// Unlike power-of-two, every candidate comes from the least-loaded end of the fleet.
//
// It is a types.Router (Route, as a standalone strategy) and a types.PodScorer (ScoreAll, for
// blending with other strategies).
type LeastRequestTopKRouter struct {
	cache cache.Cache
	// clock lets tests advance ramp decay without sleeping; nil in production (time.Now).
	clock func() time.Time
}

// NewLeastRequestTopKRouter creates a LeastRequestTopKRouter backed by the global cache.
func NewLeastRequestTopKRouter() (types.Router, error) {
	c, err := cache.Get()
	if err != nil {
		return nil, err
	}
	return NewLeastRequestTopKRouterWithCache(c), nil
}

// NewLeastRequestTopKRouterWithCache creates a LeastRequestTopKRouter that reads load from the
// given cache.
func NewLeastRequestTopKRouterWithCache(c cache.Cache) *LeastRequestTopKRouter {
	return &LeastRequestTopKRouter{cache: c}
}

// newLeastRequestTopKRouterWithCacheAndClock is the test constructor for deterministic ramp decay.
func newLeastRequestTopKRouterWithCacheAndClock(c cache.Cache, clock func() time.Time) *LeastRequestTopKRouter {
	return &LeastRequestTopKRouter{cache: c, clock: clock}
}

// Cache returns the cache the router reads request counts from.
func (r *LeastRequestTopKRouter) Cache() cache.Cache { return r.cache }

func (r *LeastRequestTopKRouter) now() time.Time {
	if r.clock == nil {
		return time.Now()
	}
	return r.clock()
}

// Route implements [types.Router]: a uniform random pick among the eligible pods.
func (r *LeastRequestTopKRouter) Route(ctx *types.RoutingContext, readyPodList types.PodList) (string, error) {
	readyPods := readyPodList.All()
	if len(readyPods) == 0 {
		return "", fmt.Errorf("no ready pods available")
	}

	eligible := r.eligibleLeastLoaded(ctx, readyPods, nil)
	pick := eligible[rand.IntN(len(eligible))]
	target := readyPods[pick.index]
	if klog.V(4).Enabled() {
		klog.V(4).InfoS("least_request_top_k_selection",
			"request_id", ctx.RequestID, "target_pod", target.Name,
			"target_pod_count", pick.count,
			"min_count", eligible[0].count, "eligible_count", len(eligible), "candidate_count", len(readyPods))
	}

	targetPort := routeutil.SelectTargetPortForPodWithLeastRequestCount(r.cache, target, readyPodList.ListPortsForPod())
	ctx.SetTargetPod(target)
	if targetPort != 0 {
		ctx.SetTargetPort(targetPort)
	}
	return ctx.TargetAddress(), nil
}

// getReadySinceCounts returns each ready pod's readySince keyed by utils.GeneratePodKey, or nil
// when the cache has no ramp info. It fails open the opposite way to getRequestCounts: missing
// means "not ramping", never "ramping".
func getReadySinceCounts(c cache.Cache, readyPods []*v1.Pod) map[string]int64 {
	provider, ok := c.(cache.PodReadySinceProvider)
	if !ok {
		return nil
	}
	readySince, err := provider.GetPodsReadySince(readyPods)
	if err != nil || len(readySince) == 0 {
		return nil
	}
	return readySince
}

// applyRampAdjustment adds a penalty to each pod still inside its ramp window: the lowest count
// among the pods that are not ramping, decaying linearly to 0 over leastRequestTopKRampWindow. It
// returns counts unchanged when ramping is disabled, nothing is ramping, or every pod is (a
// just-restarted gateway sees the whole fleet as new, leaving no warm baseline to ramp toward).
//
// The floor must come from the non-ramping pods: the ramping pod is usually the true minimum, so
// a minimum over all pods would equal its own count and the penalty would always be 0.
//
// This runs on every routing decision, so the LatestPodReadySince check is a single atomic load
// that skips the per-pod work once the fleet is warm.
func applyRampAdjustment[T int | int64](c cache.Cache, now time.Time, readyPods []*v1.Pod, counts map[string]T) map[string]T {
	window := leastRequestTopKRampWindow
	if window <= 0 {
		return counts
	}
	nowNanos := now.UnixNano()
	if provider, ok := c.(cache.PodReadySinceProvider); ok {
		if latest := provider.LatestPodReadySince(); latest == 0 || time.Duration(nowNanos-latest) >= window {
			// Every pod's readySince is at least this old, so none can be ramping.
			return counts
		}
	}

	readySince := getReadySinceCounts(c, readyPods)
	if len(readySince) == 0 {
		return counts
	}

	warmMin, haveWarm := 0, false
	for _, pod := range readyPods {
		podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
		rs, tracked := readySince[podKey]
		inRamp := tracked && rs != 0 && time.Duration(nowNanos-rs) < window
		if inRamp {
			continue
		}
		if !haveWarm || int(counts[podKey]) < warmMin {
			warmMin, haveWarm = int(counts[podKey]), true
		}
	}
	if !haveWarm {
		return counts
	}

	adjusted := make(map[string]T, len(counts))
	for k, v := range counts {
		adjusted[k] = v
	}
	for _, pod := range readyPods {
		podKey := utils.GeneratePodKey(pod.Namespace, pod.Name)
		rs, tracked := readySince[podKey]
		if !tracked || rs == 0 {
			continue
		}
		elapsed := time.Duration(nowNanos - rs)
		if elapsed >= window {
			continue
		}
		if elapsed < 0 {
			elapsed = 0 // defensive against clock skew / a fake clock rewinding in tests
		}
		decay := 1 - float64(elapsed)/float64(window)
		roundedPenalty := math.Round(float64(warmMin) * decay)
		// On 64-bit builds float64(math.MaxInt) rounds up past the int range.
		penalty := math.MaxInt
		if roundedPenalty < float64(math.MaxInt) {
			penalty = int(roundedPenalty)
		}
		count := int(adjusted[podKey])
		if penalty > 0 && count > math.MaxInt-penalty {
			penalty = math.MaxInt - count
		}
		adjusted[podKey] = T(count + penalty)
		if penalty != 0 && klog.V(4).Enabled() {
			klog.V(4).InfoS("least_request_top_k_ramp_penalty",
				"target_pod", pod.Name, "real_count", counts[podKey], "effective_count", adjusted[podKey],
				"penalty", penalty, "elapsed", elapsed, "warm_floor", warmMin, "ramp_window", window)
		}
	}
	return adjusted
}

// eligibleLeastLoaded ranks private indices so the caller's pod order stays
// intact. When scores is provided, fill the unjittered scores in input order
// during the same pass. Rank on ramp-adjusted counts before applying epsilon.
func (r *LeastRequestTopKRouter) eligibleLeastLoaded(ctx *types.RoutingContext, readyPods []*v1.Pod, scores []float64) []rankedPod {
	counts := routeutil.RequestCounts(ctx, r.cache, readyPods)
	counts = applyRampAdjustment(r.cache, r.now(), readyPods, counts)
	if len(readyPods) == 0 {
		return nil
	}

	candidates := make([]rankedPod, len(readyPods))
	for i, pod := range readyPods {
		count := counts[utils.GeneratePodKey(pod.Namespace, pod.Name)]
		candidates[i] = rankedPod{index: i, count: count}
		if scores != nil {
			scores[i] = float64(count)
		}
	}
	rand.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })

	k := leastRequestTopKCandidates
	if k <= 0 || k > len(candidates) {
		k = len(candidates)
	}
	ranked := lowestCountsStable(candidates, k)

	// Sorted ascending, so once one pod exceeds min+epsilon every later one does too.
	minCount := ranked[0].count
	n := k
	if epsilon := leastRequestTopKEpsilon; epsilon >= 0 {
		for n = 1; n < k; n++ {
			if ranked[n].count-minCount > epsilon {
				break
			}
		}
	}
	// Pod keys are normally unique. If a caller repeats a key, preserve
	// ScoreAll's per-key eligibility for every occurrence of that pod.
	if scores != nil && len(counts) < len(readyPods) && n < len(readyPods) {
		keys := make(map[string]struct{}, n)
		for _, candidate := range ranked[:n] {
			pod := readyPods[candidate.index]
			keys[utils.GeneratePodKey(pod.Namespace, pod.Name)] = struct{}{}
		}
		eligible := candidates[:0]
		for _, candidate := range candidates {
			pod := readyPods[candidate.index]
			if _, ok := keys[utils.GeneratePodKey(pod.Namespace, pod.Name)]; ok {
				eligible = append(eligible, candidate)
			}
		}
		return eligible
	}
	return ranked[:n]
}

type rankedPod struct {
	index int
	count int
}

// lowestCountsStable returns the first k entries of candidates as a stable sort by ascending
// count would order them: the k lowest counts, ties kept in candidates order. It costs
// O(len(candidates) * k) instead of a full O(n log n) sort, which matters because k is small
// (AIBRIX_ROUTING_LEAST_REQUEST_TOP_K, 5 by default) while the fleet can hold thousands of pods.
// When k covers every candidate, it sorts candidates in place and returns it; otherwise it
// leaves candidates unchanged and returns a new slice of length k.
func lowestCountsStable(candidates []rankedPod, k int) []rankedPod {
	if k >= len(candidates) {
		sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].count < candidates[j].count })
		return candidates
	}
	top := make([]rankedPod, 0, k)
	for _, c := range candidates {
		if len(top) == k && c.count >= top[k-1].count {
			continue
		}
		// Insert after every entry with a count <= c.count, so equal counts keep their order.
		pos := sort.Search(len(top), func(i int) bool { return top[i].count > c.count })
		if len(top) < k {
			top = append(top, rankedPod{})
		}
		copy(top[pos+1:], top[pos:len(top)-1])
		top[pos] = c
	}
	return top
}

// ScoreAll implements [types.PodScorer] so the strategy can be blended with others. The blend
// sums normalized scores deterministically and takes the argmax, so Route's random pick has no
// equivalent there: identical scores would let the other strategy's tie-break favor the same pod
// every time. Instead each eligible pod scores its count minus fresh random jitter in
// [0, epsilon), which can reorder the eligible cluster but never lift an ineligible pod above
// it. Ineligible pods keep their plain count.
func (r *LeastRequestTopKRouter) ScoreAll(ctx *types.RoutingContext, readyPodList types.PodList) ([]float64, []bool, error) {
	pods := readyPodList.All()
	scores := make([]float64, len(pods))
	scored := make([]bool, len(pods))

	eligible := r.eligibleLeastLoaded(ctx, pods, scores)
	if epsilon := leastRequestTopKEpsilon; epsilon >= 0 {
		for _, candidate := range eligible {
			scores[candidate.index] -= rand.Float64() * float64(epsilon)
		}
	}
	for i := range scored {
		scored[i] = true
	}
	return scores, scored, nil
}

// CandidateScores implements [types.CandidateScorer]: each pod's running count, with the same
// ramp adjustment as ScoreAll, read from memory (this gateway's own counts plus the last gateway
// snapshot) instead of Redis. It leaves out ScoreAll's tie-breaking jitter: the candidate stage
// already orders equal estimates at random.
func (r *LeastRequestTopKRouter) CandidateScores(ctx *types.RoutingContext, readyPodList types.PodList) ([]float64, []bool, error) {
	pods := readyPodList.All()
	approx, shared, ok := routeutil.ApproxRunningRequests(ctx, r.cache, pods)
	if !ok {
		return nil, nil, routeutil.ErrNoRunningRequestsEstimate
	}
	scores, scored := r.scoreWithCounts(pods, shared, approx)
	return scores, scored, nil
}

// CandidateScoresWithCounts reuses the scout's read-only load estimates.
func (r *LeastRequestTopKRouter) CandidateScoresWithCounts(ctx *types.RoutingContext, pods []*v1.Pod, approx map[string]int64) ([]float64, []bool) {
	return r.scoreWithCounts(pods, routeutil.ResolvePods(ctx, r.cache, pods), approx)
}

// scoreWithCounts scores pods; shared is routeutil.ResolvePods' result for them.
// Ramp adjustment copies only when it needs to change the counts.
func (r *LeastRequestTopKRouter) scoreWithCounts(pods []*v1.Pod, shared *cache.RoutingPods, approx map[string]int64) ([]float64, []bool) {
	counts := applyRampAdjustment(r.cache, r.now(), pods, approx)
	scores := make([]float64, len(pods))
	scored := make([]bool, len(pods))
	for i, pod := range pods {
		var key string
		if shared != nil {
			key = shared.Key(i)
		} else {
			key = utils.GeneratePodKey(pod.Namespace, pod.Name)
		}
		scores[i] = float64(int(counts[key]))
		scored[i] = true
	}
	return scores, scored
}

// Polarity implements [types.PodScorer]: fewer requests is better, as for least-request.
func (r *LeastRequestTopKRouter) Polarity() types.Polarity {
	return types.PolarityLeast
}

// SubscribedMetrics implements [types.Router]. It reads the live cross-gateway running-request
// count, not a scraped metric, so there is nothing to subscribe to.
func (r *LeastRequestTopKRouter) SubscribedMetrics() []string {
	return []string{}
}

var _ types.Router = (*LeastRequestTopKRouter)(nil)
var _ types.PodScorer = (*LeastRequestTopKRouter)(nil)
