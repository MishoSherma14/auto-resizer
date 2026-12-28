/*
Copyright 2026.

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
// Package decision holds the sizing rules. It is pure: no Kubernetes client, no
// clock and no logging, so every rule can be unit tested with plain values.
//
// CPU is judged per workload (average over its pods, the same signal the HPA
// uses) and all pods get the same CPU target. Memory is judged per pod, so one
// leaking pod does not enlarge its siblings.
package decision

import (
	"maps"
	"math"
	"math/bits"
	"time"
)

// Resource is a resizable resource. CPU amounts are millicores, memory amounts are bytes.
type Resource string

const (
	CPU    Resource = "cpu"
	Memory Resource = "memory"

	// ScaleDownUtilization is the utilization, in percent, below which a request may shrink.
	ScaleDownUtilization = 40

	// shrinkPercent is what remains of the request after one shrink step.
	shrinkPercent = 80
	// memoryGrowPercent is the smallest memory growth step. Without it, memory that
	// climbs steadily would be resized by a sliver on every tick.
	memoryGrowPercent = 125

	// optimizeHeadroomPercent sizes an optimized request so that the highest usage of
	// the window sits a fifth below the target: at a target of 80, peak x 1.5.
	optimizeHeadroomPercent = 120

	mebibyte = 1 << 20
)

// Config is the validated policy.
type Config struct {
	TargetUtilization int64
	ScaleUpAfter      time.Duration
	ScaleDownAfter    time.Duration
	MaxPerPod         map[Resource]int64
	MaxGrowthFactor   int64
	// OptimizeWindow is how much usage history is needed before a request may drop
	// below the manifest. Zero turns that off.
	OptimizeWindow time.Duration
	// OptimizeMinimum is the least a request may be lowered to.
	OptimizeMinimum map[Resource]int64
	// MaxSampleAge is the age after which a metrics sample is ignored.
	MaxSampleAge time.Duration
}

// Size is a request with its limit. Zero means unset.
type Size struct {
	Request int64
	Limit   int64
}

// Container is one resizable container.
type Container struct {
	Name string
	// Current is what the pod spec asks for now.
	Current map[Resource]Size
	// Base is what the manifest (ReplicaSet template) asks for.
	Base map[Resource]Size
	// Usage has no entry when the metric is missing. Missing is never zero.
	Usage map[Resource]int64
	// RestartOnResize marks resources whose resizePolicy restarts the container.
	RestartOnResize map[Resource]bool
}

// Pod is one running pod of a workload.
type Pod struct {
	Name string
	// SampleTime is when Usage was measured. Zero means there are no metrics.
	SampleTime time.Time
	// Initializing pods are left out of the CPU average, as the HPA does, so a
	// startup burst is not mistaken for load.
	Initializing bool
	// ResizePending means the node could not yet apply an earlier resize.
	ResizePending bool
	Guaranteed    bool
	Containers    []Container
}

// HPA is the state of the HPA that scales the workload.
type HPA struct {
	// Exists is true only if the HPA scales on CPU.
	Exists bool
	AtMax  bool
	// TargetUtilization is the lowest utilization target per resource, if it has one.
	TargetUtilization map[Resource]int64
}

// Workload is one ReplicaSet with its running pods.
type Workload struct {
	HPA  HPA
	Pods []Pod
}

// Change is one container resource to resize.
type Change struct {
	Pod       string
	Container string
	Resource  Resource
	From, To  Size
	// Usage is the consumption that led to the change.
	Usage int64
	// Goal is the request that repeated shrink steps lead to. Zero when growing.
	Goal int64
}

// Grows reports whether the change is an increase.
func (c Change) Grows() bool { return c.To.Request > c.From.Request }

// NoteCode says why something that may need attention was not (fully) done.
type NoteCode string

const (
	// NoteAtCap: maxPerPod or maxGrowthFactor stops the growth the load asks for.
	NoteAtCap NoteCode = "AtCap"
	// NoteNoBase: the manifest has no request, so utilization or growth is undefined.
	NoteNoBase NoteCode = "NoManifestRequest"
	// NoteRestartPolicy: resizing would restart the container.
	NoteRestartPolicy NoteCode = "ResizeWouldRestart"
	// NoteResizePending: the node has no room for the previous resize.
	NoteResizePending NoteCode = "ResizePending"
	// NotePinnedLimit: the manifest sets limit == request, so lowering the request
	// below it would also lower the limit. Such containers are not optimized.
	NotePinnedLimit NoteCode = "LimitEqualsRequest"
	// NoteNoMetrics: no pod of the workload has fresh metrics.
	NoteNoMetrics NoteCode = "NoFreshMetrics"
)

// Note is comparable, so callers can report each one once. Pod is empty when the
// note concerns the whole workload.
type Note struct {
	Code      NoteCode
	Pod       string
	Container string
	Resource  Resource
}

// State is what one evaluation of a workload hands to the next.
type State struct {
	// since holds when each condition became true, in sample time. A condition that is
	// not confirmed on an evaluation is dropped, which restarts its timer.
	since map[string]time.Time
	// peaks is the usage history of the busiest pod, per container and resource.
	peaks map[usageKey]history
}

type usageKey struct {
	container string
	resource  Resource
}

// WithoutTimers keeps the usage history but restarts every timer.
func (s State) WithoutTimers() State { return State{peaks: s.peaks} }

// Result is the outcome of one evaluation.
type Result struct {
	Changes []Change
	Notes   []Note
}

type evaluation struct {
	cfg     Config
	now     time.Time
	hpa     HPA
	prev    State
	next    State
	changes []Change
	notes   []Note
	noted   map[Note]bool
}

// Evaluate applies the rules to one workload. It does not modify its arguments;
// pass the returned State to the next evaluation of the same workload.
func Evaluate(cfg Config, now time.Time, w Workload, prev State) (Result, State) {
	e := &evaluation{
		cfg: cfg, now: now, hpa: w.HPA, prev: prev, noted: map[Note]bool{},
		next: State{since: map[string]time.Time{}, peaks: map[usageKey]history{}},
	}

	pods := clonePods(w.Pods)
	var fresh []*Pod
	for i := range pods {
		p := &pods[i]
		if !p.SampleTime.IsZero() && now.Sub(p.SampleTime) <= cfg.MaxSampleAge {
			fresh = append(fresh, p)
		}
		if p.ResizePending {
			e.note(Note{Code: NoteResizePending, Pod: p.Name})
		}
	}
	if len(pods) > 0 && len(fresh) == 0 {
		e.note(Note{Code: NoteNoMetrics})
	}

	e.recordUsage(fresh)
	for _, name := range containerNames(fresh) {
		e.cpu(pods, fresh, name)
	}
	for _, p := range fresh {
		for i := range p.Containers {
			e.memory(p, &p.Containers[i])
		}
	}
	return Result{Changes: e.changes, Notes: e.notes}, e.next
}

func (e *evaluation) cpu(all []Pod, fresh []*Pod, name string) {
	var usage, request, peak, count int64
	var sampled time.Time
	for _, p := range fresh {
		c := p.container(name)
		if c == nil || p.Initializing {
			continue
		}
		if !e.managed(c, CPU) {
			return
		}
		used, ok := c.Usage[CPU]
		if !ok {
			continue
		}
		usage += used
		request += c.Current[CPU].Request
		peak = max(peak, used)
		count++
		if sampled.IsZero() || p.SampleTime.Before(sampled) {
			sampled = p.SampleTime
		}
	}
	if count == 0 {
		return
	}

	switch {
	case above(usage, request, e.cfg.TargetUtilization):
		if e.hpa.Exists && !e.hpa.AtMax {
			return // The HPA still has replicas to add.
		}
		if !e.heldFor("cpu/up/"+name, sampled, e.cfg.ScaleUpAfter) {
			return
		}
		want := mulDivCeil(usage, 100, count*e.cfg.TargetUtilization)
		for _, p := range fresh {
			if c := p.container(name); c != nil {
				e.grow(p, c, CPU, want, want, usage/count)
			}
		}

	case below(usage, request, ScaleDownUtilization) || e.oversized(fresh, name):
		// Shrinking needs the full picture: a pod without metrics may be the busy one.
		if int(count) != len(all) || !e.aboveFloor(fresh, name) {
			return
		}
		if !e.heldFor("cpu/down/"+name, sampled, e.cfg.ScaleDownAfter) {
			return
		}
		for _, p := range fresh {
			if c := p.container(name); c != nil {
				e.shrink(p, c, CPU, peak)
			}
		}
	}
}

func (e *evaluation) memory(p *Pod, c *Container) {
	used, ok := c.Usage[Memory]
	if !e.managed(c, Memory) || !ok {
		return
	}
	request := c.Current[Memory].Request
	switch {
	case above(used, request, e.cfg.TargetUtilization):
		need := mulDivCeil(used, 100, e.cfg.TargetUtilization)
		e.grow(p, c, Memory, need, max(need, mulDivCeil(request, memoryGrowPercent, 100)), used)

	case below(used, request, ScaleDownUtilization) && request > e.floor(p, c, Memory),
		e.aboveGoal(p, c, Memory):
		if e.heldFor("memory/down/"+p.Name+"/"+c.Name, p.SampleTime, e.cfg.ScaleDownAfter) {
			e.shrink(p, c, Memory, used)
		}
	}
}

// managed reports whether the rules can apply to the container's resource.
func (e *evaluation) managed(c *Container, r Resource) bool {
	if c.Base[r].Request <= 0 || c.Current[r].Request <= 0 {
		e.note(Note{Code: NoteNoBase, Container: c.Name, Resource: r})
		return false
	}
	return true
}

// grow raises the request to want, as far as the caps allow. need is the part of
// want that the load asks for; falling short of it is reported.
func (e *evaluation) grow(p *Pod, c *Container, r Resource, need, want, usage int64) {
	from, base := c.Current[r], c.Base[r]
	if want <= from.Request || p.ResizePending || !e.managed(c, r) {
		return
	}
	if c.RestartOnResize[r] {
		e.note(Note{Code: NoteRestartPolicy, Container: c.Name, Resource: r})
		return
	}

	budget := e.cfg.MaxPerPod[r]
	limitBudget := budget
	for i := range p.Containers {
		if o := &p.Containers[i]; o.Name != c.Name {
			size := o.Current[r]
			budget -= size.Request
			limitBudget -= max(size.Request, size.Limit)
		}
	}
	ceiling := min(budget, mulDivCeil(base.Request, e.cfg.MaxGrowthFactor, 1))
	if need > ceiling {
		e.note(Note{Code: NoteAtCap, Pod: p.Name, Container: c.Name, Resource: r})
	}

	to := Size{Request: min(roundUp(want, r), ceiling)}
	if to.Request <= from.Request {
		return
	}
	switch {
	case from.Limit == 0:
	case limitEqualsRequest(base, from):
		to.Limit = to.Request
	default:
		// The limit keeps the manifest's ratio, stays within maxPerPod, and never drops.
		to.Limit = max(min(limitFor(to.Request, base, from, r), limitBudget), from.Limit, to.Request)
	}
	e.apply(p, c, r, to, usage)
}

// recordUsage adds the busiest pod's usage to the history of every container.
func (e *evaluation) recordUsage(fresh []*Pod) {
	if e.cfg.OptimizeWindow <= 0 {
		return
	}
	for k, h := range e.prev.peaks {
		e.next.peaks[k] = h.prune(e.now, e.cfg.OptimizeWindow)
	}
	for _, p := range fresh {
		for i := range p.Containers {
			c := &p.Containers[i]
			for r, used := range c.Usage {
				if r == CPU && p.Initializing {
					continue
				}
				k := usageKey{c.Name, r}
				e.next.peaks[k] = e.next.peaks[k].add(p.SampleTime, used, e.cfg.OptimizeWindow)
			}
		}
	}
}

// floor is the lowest request a container may shrink to. It is the manifest's, until a
// full window of history shows that the container needs less.
func (e *evaluation) floor(p *Pod, c *Container, r Resource) int64 {
	base := c.Base[r]
	if e.cfg.OptimizeWindow <= 0 || c.RestartOnResize[r] {
		return base.Request
	}
	if p.Guaranteed || limitEqualsRequest(base, c.Current[r]) {
		e.note(Note{Code: NotePinnedLimit, Container: c.Name, Resource: r})
		return base.Request
	}
	peak, known := e.next.peaks[usageKey{c.Name, r}].peak(e.now, e.cfg.OptimizeWindow)
	if !known {
		return base.Request
	}
	// A smaller request raises the utilization the HPA sees. The peak has to stay
	// clear of its target, or saving on requests would only add replicas.
	target := e.cfg.TargetUtilization
	if t := e.hpa.TargetUtilization[r]; t > 0 {
		target = min(target, t)
	}
	goal := roundUp(mulDivCeil(peak, optimizeHeadroomPercent, target), r)
	return min(base.Request, max(goal, e.cfg.OptimizeMinimum[r]))
}

// aboveGoal reports whether history shows that the request is too large, however busy
// the pod is right now. The 10% margin avoids chasing small moves of the peak.
func (e *evaluation) aboveGoal(p *Pod, c *Container, r Resource) bool {
	floor := e.floor(p, c, r)
	return floor < c.Base[r].Request && above(c.Current[r].Request, floor, 110)
}

func (e *evaluation) oversized(pods []*Pod, name string) bool {
	for _, p := range pods {
		if c := p.container(name); c != nil && e.aboveGoal(p, c, CPU) {
			return true
		}
	}
	return false
}

// shrink takes one step down, never below the floor or what usage needs.
func (e *evaluation) shrink(p *Pod, c *Container, r Resource, usage int64) {
	from, base := c.Current[r], c.Base[r]
	if c.RestartOnResize[r] {
		return
	}
	floor := e.floor(p, c, r)
	to := Size{Request: max(
		floor,
		roundUp(mulDivCeil(from.Request, shrinkPercent, 100), r),
		roundUp(mulDivCeil(usage, 100, e.cfg.TargetUtilization), r),
	)}
	if to.Request >= from.Request {
		return
	}
	switch {
	case from.Limit == 0:
	case limitEqualsRequest(base, from):
		to.Limit = to.Request
	default:
		// Below the manifest only the request drops. It is what reserves node capacity;
		// lowering the limit too would save nothing and risk throttling or an OOM kill.
		scaled := limitFor(max(to.Request, base.Request), base, from, r)
		to.Limit = max(min(scaled, from.Limit), to.Request)
	}
	before := len(e.changes)
	e.apply(p, c, r, to, usage)
	if len(e.changes) > before {
		e.changes[before].Goal = floor
	}
}

// apply records the change and updates the working copy, so that later decisions
// for the same pod see it.
func (e *evaluation) apply(p *Pod, c *Container, r Resource, to Size, usage int64) {
	from := c.Current[r]
	c.Current[r] = to
	if !p.Guaranteed && p.wouldBeGuaranteed() {
		// The API server rejects a resize that changes the QoS class, so keep the
		// request just under the limit.
		if r == CPU {
			to.Request--
		} else {
			to.Request -= mebibyte
		}
		if to.Request <= 0 || (to.Request <= from.Request && to.Limit >= from.Limit) {
			c.Current[r] = from
			return
		}
		c.Current[r] = to
	}
	e.changes = append(e.changes, Change{
		Pod: p.Name, Container: c.Name, Resource: r, From: from, To: to, Usage: usage,
	})
}

// heldFor tracks a condition that is true now and reports whether it has been true
// for d. The timer restarts once it has fired.
func (e *evaluation) heldFor(key string, sampled time.Time, d time.Duration) bool {
	since, ok := e.prev.since[key]
	if !ok {
		since = sampled
	}
	if sampled.Sub(since) >= d {
		return true
	}
	e.next.since[key] = since
	return false
}

func (e *evaluation) aboveFloor(pods []*Pod, name string) bool {
	for _, p := range pods {
		if c := p.container(name); c != nil && c.Current[CPU].Request > e.floor(p, c, CPU) {
			return true
		}
	}
	return false
}

func (e *evaluation) note(n Note) {
	if !e.noted[n] {
		e.noted[n] = true
		e.notes = append(e.notes, n)
	}
}

func (p *Pod) container(name string) *Container {
	for i := range p.Containers {
		if p.Containers[i].Name == name {
			return &p.Containers[i]
		}
	}
	return nil
}

func (p *Pod) wouldBeGuaranteed() bool {
	for i := range p.Containers {
		for _, r := range []Resource{CPU, Memory} {
			if s := p.Containers[i].Current[r]; s.Limit == 0 || s.Request != s.Limit {
				return false
			}
		}
	}
	return true
}

// limitEqualsRequest reports whether the manifest pins the limit to the request. The
// manifest decides, because a growing request can also meet a limit by coincidence.
func limitEqualsRequest(base, current Size) bool {
	if base.Limit == 0 {
		return current.Limit == current.Request
	}
	return base.Limit == base.Request
}

// limitFor scales the limit with the request, using the manifest's ratio when it has one.
func limitFor(request int64, base, current Size, r Resource) int64 {
	ratio := base
	if ratio.Limit == 0 {
		ratio = current
	}
	if request == ratio.Request {
		return ratio.Limit
	}
	return roundUp(mulDivCeil(request, ratio.Limit, ratio.Request), r)
}

func above(usage, request, percent int64) bool {
	return float64(usage)*100 > float64(request)*float64(percent)
}

func below(usage, request, percent int64) bool {
	return float64(usage)*100 < float64(request)*float64(percent)
}

// roundUp rounds memory to whole MiB; CPU is already in whole millicores.
func roundUp(v int64, r Resource) int64 {
	if r != Memory || v > math.MaxInt64-mebibyte {
		return v
	}
	return (v + mebibyte - 1) / mebibyte * mebibyte
}

// mulDivCeil returns ceil(a*b/c) for non-negative a, b and positive c. The product
// may exceed 64 bits (bytes times bytes); an oversized result saturates.
func mulDivCeil(a, b, c int64) int64 {
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	if hi >= uint64(c) {
		return math.MaxInt64
	}
	q, rem := bits.Div64(hi, lo, uint64(c))
	if q >= math.MaxInt64 {
		return math.MaxInt64
	}
	if rem > 0 {
		q++
	}
	return int64(q)
}

func containerNames(pods []*Pod) []string {
	var names []string
	seen := map[string]bool{}
	for _, p := range pods {
		for i := range p.Containers {
			if n := p.Containers[i].Name; !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
	}
	return names
}

func clonePods(in []Pod) []Pod {
	out := make([]Pod, len(in))
	for i, p := range in {
		p.Containers = append([]Container(nil), p.Containers...)
		for j := range p.Containers {
			current := make(map[Resource]Size, len(p.Containers[j].Current))
			maps.Copy(current, p.Containers[j].Current)
			p.Containers[j].Current = current
		}
		out[i] = p
	}
	return out
}
