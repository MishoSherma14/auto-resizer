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

	// minNodeShare: room for less than a tenth more CPU counts as none. Handing out
	// crumbs would help no pod and hide that the node is full.
	minNodeShare = 10

	// oomGrowPercent is the size after an OOM kill, in percent of the size before.
	oomGrowPercent = 150
	// minOOMGrowPercent: a limit raised by less than this would only end in another kill.
	minOOMGrowPercent = 10
	// oomRecent is how old an OOM kill may be and still be answered. It outlasts the
	// longest crash-loop back-off, five minutes.
	oomRecent = 10 * time.Minute
	// oomMemory is how long memory does not shrink after an OOM kill.
	oomMemory = 24 * time.Hour
	// maxOOMAnswers is how often in a row memory is raised for OOM kills without proof
	// that it helps. A resize can be reported as done and still have no effect: a kubelet
	// that resizes a container between two crashes leaves the pod's cgroup at the old limit.
	maxOOMAnswers = 3
	// oomStable is how long a container must run without a kill to count as rescued. It
	// is longer than the longest crash-loop back-off.
	oomStable = oomRecent

	// More replicas are judged once there are a quarter more. They helped if the average
	// usage per pod dropped by at least 5%. A rise of 10% means that the load has grown.
	judgeReplicasPercent = 125
	helpedPercent        = 95
	loadGrewPercent      = 110
	// throttledPercent of the limit: usage this high hides how much the pods need.
	throttledPercent = 90

	mebibyte = 1 << 20
)

// Config is the validated policy.
type Config struct {
	TargetUtilization int64
	ScaleUpAfter      time.Duration
	ScaleDownAfter    time.Duration
	// MaxPerPod and MaxGrowthFactor are optional caps; a missing or zero value is no cap.
	// The room on the node always limits growth.
	MaxPerPod       map[Resource]int64
	MaxGrowthFactor int64
	// OptimizeWindow is how much usage history is needed before a request may drop
	// below the manifest. Zero turns that off.
	OptimizeWindow time.Duration
	// OptimizeMinimum is the least a request may be lowered to.
	OptimizeMinimum map[Resource]int64
	// MaxReplicasFactor caps an HPA's maxReplicas at this multiple of its original
	// value. Zero is no cap, 1 leaves the HPA alone.
	MaxReplicasFactor int64
	// NodeReservePercent of a node's allocatable is never given to growing pods, so that
	// pods of other workloads can still be started there. Zero reserves nothing.
	NodeReservePercent int64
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
	// OOMKilledAt is when the container was last killed for lack of memory, if ever.
	OOMKilledAt time.Time
	// OOMStartedAt is when the container that was killed then had been started.
	OOMStartedAt time.Time
	// Running means that the container runs right now.
	Running bool
	// KilledAtStartup means that this kill came within moments of the container's start.
	KilledAtStartup bool
	// LearnedMemory is the memory request new pods start with instead of the manifest's.
	// Zero when nothing was learned.
	LearnedMemory int64
}

// Pod is one running pod of a workload.
type Pod struct {
	Name string
	// Node is the key into Workload.Free.
	Node string
	// SampleTime is when Usage was measured. Zero means there are no metrics.
	SampleTime time.Time
	// Initializing pods are left out of the CPU average, as the HPA does, so a
	// startup burst is not mistaken for load.
	Initializing bool
	// ResizePending means the node could not yet apply an earlier resize.
	ResizePending bool
	// Down means that no container of the pod is running and that it is waiting out a
	// crash-loop back-off, so that nobody can be connected to it.
	Down       bool
	Guaranteed bool
	Containers []Container
}

// HPA is the state of the HPA that scales the workload.
type HPA struct {
	// Exists is true only if the HPA scales on CPU.
	Exists bool
	AtMax  bool
	// TargetUtilization is the lowest utilization target per resource, if it has one.
	TargetUtilization map[Resource]int64
	// CurrentReplicas and MaxReplicas are the HPA's present values. OriginalMax is what
	// MaxReplicas was before the controller raised it, or MaxReplicas itself.
	CurrentReplicas, MaxReplicas, OriginalMax int64
	// ChangedElsewhere means that someone else, such as a GitOps tool, has set
	// MaxReplicas since the controller raised it.
	ChangedElsewhere bool
	// NoRoom means that no node can take one more replica without using its reserve.
	NoRoom bool
}

// HPAAction is what to do with the workload's HPA.
type HPAAction string

const (
	// HPARaise raises maxReplicas by one.
	HPARaise HPAAction = "Raise"
	// HPARestore sets maxReplicas back to its original value.
	HPARestore HPAAction = "Restore"
	// HPARelease accepts the value set by someone else as the new original.
	HPARelease HPAAction = "Release"
)

// Workload is one ReplicaSet with its running pods.
type Workload struct {
	HPA  HPA
	Pods []Pod
	// Free is what each node could still give, that is allocatable minus requested.
	// A node that is not listed does not limit growth.
	Free map[string]map[Resource]int64
	// Allocatable is the size of each node, from which its reserve is calculated.
	Allocatable map[string]map[Resource]int64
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
	// OOMKilled means that the change answers an OOM kill, not a metric.
	OOMKilled bool
	// Reverted means that earlier growth is taken back because it did not help.
	Reverted bool
}

// Recreation is a pod that only a new pod with more memory can replace.
type Recreation struct {
	Pod       string
	Container string
	// Manifest and Failed are the memory the container should have had and the most
	// memory it certainly had. To is the memory to try next, zero if a cap forbids more.
	Manifest, Failed, To Size
}

// Grows reports whether the change is an increase.
func (c Change) Grows() bool { return c.To.Request > c.From.Request }

// NoteCode says why something that may need attention was not (fully) done.
type NoteCode string

const (
	// NoteAtCap: maxPerPod or maxGrowthFactor stops the growth the load asks for.
	NoteAtCap NoteCode = "AtCap"
	// NoteNodeFull: the node has no room for the growth the load asks for.
	NoteNodeFull NoteCode = "NodeFull"
	// NoteNoBase: the manifest has no request, so utilization or growth is undefined.
	NoteNoBase NoteCode = "NoManifestRequest"
	// NoteRestartPolicy: resizing would restart the container.
	NoteRestartPolicy NoteCode = "ResizeWouldRestart"
	// NoteResizePending: the node has no room for the previous resize.
	NoteResizePending NoteCode = "ResizePending"
	// NoteReplicasAtCap: every pod is at its cap and maxReplicas may not grow further.
	NoteReplicasAtCap NoteCode = "ReplicasAtCap"
	// NoteHPAChangedElsewhere: maxReplicas was raised, then set by someone else.
	NoteHPAChangedElsewhere NoteCode = "HPAChangedElsewhere"
	// NotePinnedLimit: the manifest sets limit == request, so lowering the request
	// below it would also lower the limit. Such containers are not optimized.
	NotePinnedLimit NoteCode = "LimitEqualsRequest"
	// NoteNoMetrics: no pod of the workload has fresh metrics.
	NoteNoMetrics NoteCode = "NoFreshMetrics"
	// NoteGrowthNoHelp: the container is still OOMKilled after its memory was raised.
	NoteGrowthNoHelp NoteCode = "GrowthDidNotHelp"
	// NoteReplicasNoHelp: more replicas did not lower the CPU usage per pod.
	NoteReplicasNoHelp NoteCode = "ReplicasDidNotHelp"
	// NoteClusterFull: one more replica would use up the reserve of its node.
	NoteClusterFull NoteCode = "ClusterFull"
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
	// oomHandled holds the last OOM kill already answered, per pod and container.
	oomHandled map[string]time.Time
	// oomLast holds the last OOM kill per container name, whichever the pod.
	oomLast map[string]time.Time
	// oomRuns holds the unproven answers to OOM kills, per pod and container.
	oomRuns map[string]oomRun
	// scaleOut is what the effect of more replicas is measured against.
	scaleOut scaleOut
}

// oomRun is a series of OOM kills that were answered without proof that it helped.
type oomRun struct {
	answers int
	// before is the size to go back to.
	before   Size
	killedAt time.Time
	// raisedAt is when memory was last raised.
	raisedAt time.Time
	gaveUp   bool
	// raised is false if there was never room for a raise; short tells why.
	raised bool
	short  NoteCode
	// atStartup means that every kill came within moments of the container's start.
	atStartup bool
}

// failure is why the container is still OOMKilled.
func (r oomRun) failure() NoteCode {
	if r.raised {
		return NoteGrowthNoHelp
	}
	return r.short
}

// scaleOut is the number of pods and their average CPU usage when maxReplicas was raised.
type scaleOut struct{ pods, usage int64 }

type usageKey struct {
	container string
	resource  Resource
}

// WithoutTimers keeps the usage history but restarts every timer.
func (s State) WithoutTimers() State {
	s.since = nil
	return s
}

// WithoutAnswers forgets which OOM kills were answered, so that recent ones are looked
// at again. It is for answers that were only logged.
func (s State) WithoutAnswers() State {
	s.oomHandled, s.oomRuns = nil, nil
	return s
}

// Result is the outcome of one evaluation.
type Result struct {
	Changes []Change
	Notes   []Note
	// HPA is empty when the HPA is to be left alone.
	HPA HPAAction
	// Recreate lists pods that cannot be helped in place.
	Recreate []Recreation
}

type evaluation struct {
	cfg     Config
	now     time.Time
	hpa     HPA
	free    map[string]map[Resource]int64
	size    map[string]map[Resource]int64
	prev    State
	next    State
	changes []Change
	notes   []Note
	noted   map[Note]bool
	action  HPAAction

	recreate []Recreation
	// answered marks containers whose memory was already raised for an OOM kill.
	answered map[string]bool
	// cappedSince is the sample time of the evidence that CPU is short although every
	// pod is at its cap. Zero when that is not so.
	cappedSince time.Time
}

// Evaluate applies the rules to one workload. It does not modify its arguments;
// pass the returned State to the next evaluation of the same workload.
func Evaluate(cfg Config, now time.Time, w Workload, prev State) (Result, State) {
	e := &evaluation{
		cfg: cfg, now: now, hpa: w.HPA, free: map[string]map[Resource]int64{}, size: w.Allocatable,
		prev: prev, noted: map[Note]bool{}, answered: map[string]bool{},
		next: State{
			since: map[string]time.Time{}, peaks: map[usageKey]history{},
			oomHandled: map[string]time.Time{}, oomLast: maps.Clone(prev.oomLast),
			oomRuns: map[string]oomRun{}, scaleOut: prev.scaleOut,
		},
	}

	for node, free := range w.Free {
		e.free[node] = maps.Clone(free)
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

	// First, and for pods without metrics too: a crash-looping container has none.
	for i := range pods {
		for j := range pods[i].Containers {
			e.oomKill(&pods[i], &pods[i].Containers[j])
		}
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
	e.replicas(pods)
	return Result{Changes: e.changes, Notes: e.notes, HPA: e.action, Recreate: e.recreate}, e.next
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
		// Waiting makes sense only while the pods still cope. With the HPA exhausted, or
		// usage beyond the request, a liveness probe may fail before the wait is over.
		urgent := e.hpa.Exists || usage >= request
		if !urgent && !e.heldFor("cpu/up/"+name, sampled, e.cfg.ScaleUpAfter) {
			return
		}
		want := mulDivCeil(usage, 100, count*e.cfg.TargetUtilization)
		capped := true
		for _, p := range fresh {
			if c := p.container(name); c != nil {
				capped = capped && c.Current[CPU].Request >= min(want, e.ceiling(p, c, CPU))
				e.grow(p, c, CPU, want, want, usage/count)
			}
		}
		if capped {
			e.cappedSince = sampled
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
	if key := p.Name + "/" + c.Name; e.answered[key] || e.next.oomRuns[key].gaveUp {
		return
	}
	if !e.managed(c, Memory) || !ok {
		return
	}
	request := c.Current[Memory].Request
	switch {
	case above(used, request, e.cfg.TargetUtilization):
		need := mulDivCeil(used, 100, e.cfg.TargetUtilization)
		e.grow(p, c, Memory, need, max(need, mulDivCeil(request, memoryGrowPercent, 100)), used)

	case !e.next.oomLast[c.Name].IsZero() && e.now.Sub(e.next.oomLast[c.Name]) < oomMemory:
		// Usage between spikes says nothing about the spike that killed the container.
	case below(used, request, ScaleDownUtilization) && request > e.floor(p, c, Memory),
		e.aboveGoal(p, c, Memory):
		if e.heldFor("memory/down/"+p.Name+"/"+c.Name, p.SampleTime, e.cfg.ScaleDownAfter) {
			e.shrink(p, c, Memory, used)
		}
	}
}

// oomKill raises request and limit by half when the container was just killed for lack
// of memory. Metrics often miss such a spike, and restarting at the same size would end
// the same way. If the kills go on and nothing shows that the growth took effect, it is
// taken back: it would only reserve memory that other workloads need.
//
// Without room for a larger limit nothing is raised, since a larger request alone does not
// help. The kill stays unanswered until there is room. Kills at startup are counted even
// so, because a new pod may find room on another node.
func (e *evaluation) oomKill(p *Pod, c *Container) {
	key := p.Name + "/" + c.Name
	run := e.openRun(key, c)
	retry := run.gaveUp && !run.raised && e.oomShortage(p, c) == ""
	if retry {
		delete(e.next.oomRuns, key)
		run = oomRun{}
	}
	if run.gaveUp {
		e.note(Note{Code: run.failure(), Pod: p.Name, Container: c.Name, Resource: Memory})
		e.replace(p, c, run)
	}
	if c.OOMKilledAt.IsZero() || e.now.Sub(c.OOMKilledAt) > oomRecent {
		return
	}
	if e.next.oomLast == nil {
		e.next.oomLast = map[string]time.Time{}
	}
	if c.OOMKilledAt.After(e.next.oomLast[c.Name]) {
		e.next.oomLast[c.Name] = c.OOMKilledAt
	}
	if !retry && e.prev.oomHandled[key].Equal(c.OOMKilledAt) {
		e.next.oomHandled[key] = c.OOMKilledAt
		return
	}
	if run.answers >= maxOOMAnswers {
		e.next.oomHandled[key] = c.OOMKilledAt
		// A container that was started before the last raise says nothing about it. And
		// one that runs may run because of it: taking its memory away could kill it.
		if c.Running || !c.OOMStartedAt.After(run.raisedAt) {
			return
		}
		run.gaveUp, run.killedAt = true, c.OOMKilledAt
		run.atStartup = run.atStartup && c.KilledAtStartup
		e.next.oomRuns[key] = run
		e.note(Note{Code: run.failure(), Pod: p.Name, Container: c.Name, Resource: Memory})
		e.revert(p, c, run.before)
		return
	}
	if p.ResizePending {
		return // Still unanswered; try again once the node has applied the last resize.
	}
	e.next.oomHandled[key] = c.OOMKilledAt
	if !e.managed(c, Memory) {
		return
	}
	size, want := c.Current[Memory], oomWant(c)
	if code := e.oomShortage(p, c); code != "" {
		e.note(Note{Code: code, Pod: p.Name, Container: c.Name, Resource: Memory})
		if !c.KilledAtStartup {
			delete(e.next.oomHandled, key)
			return
		}
		if run.answers == 0 {
			run.before, run.atStartup = size, true
		}
		run.answers++
		run.killedAt, run.short = c.OOMKilledAt, code
		e.next.oomRuns[key] = run
		return
	}
	before := len(e.changes)
	e.grow(p, c, Memory, want, want, max(size.Limit, size.Request))
	grown := len(e.changes) > before
	if grown {
		e.changes[before].OOMKilled = true
		e.answered[key] = true
	}
	if grown || run.answers > 0 {
		if run.answers == 0 {
			run.before, run.atStartup = size, true
		}
		run.atStartup = run.atStartup && c.KilledAtStartup
		run.answers++
		run.killedAt, run.raisedAt, run.raised = c.OOMKilledAt, e.now, true
		e.next.oomRuns[key] = run
	}
}

// oomWant is the request that answers an OOM kill.
func oomWant(c *Container) int64 {
	size, base := c.Current[Memory], c.Base[Memory]
	if size.Limit <= 0 || base.Limit <= 0 {
		return mulDivCeil(size.Request, oomGrowPercent, 100)
	}
	// The limit is what was hit, so size the request for a limit half as large again.
	limit := mulDivCeil(size.Limit, oomGrowPercent, 100)
	return max(size.Request+1, mulDivCeil(limit, base.Request, base.Limit))
}

// oomShortage returns why the container's memory limit cannot be raised by a useful
// amount, or nothing if it can.
func (e *evaluation) oomShortage(p *Pod, c *Container) NoteCode {
	size := c.Current[Memory]
	if size.Limit <= 0 || c.RestartOnResize[Memory] {
		return ""
	}
	to, _ := e.target(p, c, Memory, oomWant(c))
	if !below(to.Limit, size.Limit, 100+minOOMGrowPercent) {
		return ""
	}
	if free, ok := e.free[p.Node][Memory]; ok &&
		below(size.Request+free-e.reserve(p.Node, Memory), size.Limit, 100+minOOMGrowPercent) {
		return NoteNodeFull
	}
	return NoteAtCap
}

// openRun returns the container's series of unproven answers and keeps it for the next
// evaluation. The series ends when usage above the old limit proves that the growth took
// effect, or when the container has lasted long enough without another kill.
func (e *evaluation) openRun(key string, c *Container) oomRun {
	run, ok := e.prev.oomRuns[key]
	if !ok {
		return oomRun{}
	}
	proven := run.before.Limit > 0 && c.Usage[Memory] > run.before.Limit
	lasted := e.now.Sub(run.killedAt)
	if c.OOMKilledAt.After(run.killedAt) {
		lasted = c.OOMKilledAt.Sub(run.killedAt)
	}
	if proven || lasted > oomStable {
		return oomRun{}
	}
	e.next.oomRuns[key] = run
	return run
}

// replace proposes a new pod with half as much memory again. The new size takes effect
// there, because the pod's cgroup is created with it. Only a pod that is down is replaced:
// it serves nobody, so no session is cut.
func (e *evaluation) replace(p *Pod, c *Container, run oomRun) {
	base := c.Base[Memory]
	if !run.atStartup || !p.Down || base.Limit <= 0 || run.before.Limit <= 0 || c.RestartOnResize[Memory] {
		return
	}
	limit := roundUp(mulDivCeil(run.before.Limit, oomGrowPercent, 100), Memory)
	to := Size{Limit: limit, Request: min(roundUp(mulDivCeil(limit, base.Request, base.Limit), Memory), limit)}
	if f := e.cfg.MaxGrowthFactor; f > 0 && to.Request > mulDivCeil(base.Request, f, 1) {
		to = Size{}
	}
	if budget, ok := e.cfg.MaxPerPod[Memory]; ok {
		for i := range p.Containers {
			if o := &p.Containers[i]; o.Name != c.Name {
				budget -= max(o.Current[Memory].Request, o.Current[Memory].Limit)
			}
		}
		if to.Limit > budget {
			to = Size{}
		}
	}
	e.recreate = append(e.recreate, Recreation{Pod: p.Name, Container: c.Name, Manifest: base, Failed: run.before, To: to})
}

// revert takes memory back to an earlier, smaller size.
func (e *evaluation) revert(p *Pod, c *Container, to Size) {
	from := c.Current[Memory]
	if to.Request >= from.Request {
		return
	}
	before := len(e.changes)
	e.apply(p, c, Memory, to, max(from.Limit, from.Request))
	if len(e.changes) > before {
		e.changes[before].Reverted = true
		e.answered[p.Name+"/"+c.Name] = true
	}
}

// replicas is the last resort: once no pod can get more CPU and the HPA is at its
// maximum, the maximum grows one replica at a time. It returns to the original when the
// extra replicas are no longer used.
func (e *evaluation) replicas(pods []Pod) {
	h := e.hpa
	if !h.Exists || e.cfg.MaxReplicasFactor == 1 {
		return
	}
	switch {
	case h.ChangedElsewhere:
		// Waiting keeps this from becoming a tug-of-war with a GitOps tool.
		e.note(Note{Code: NoteHPAChangedElsewhere})
		if e.heldFor("hpa/release", e.now, e.cfg.ScaleDownAfter) {
			e.action = HPARelease
			e.next.scaleOut = scaleOut{}
		}

	case !e.cappedSince.IsZero() && h.AtMax:
		if f := e.cfg.MaxReplicasFactor; f > 0 && h.MaxReplicas >= h.OriginalMax*f {
			e.note(Note{Code: NoteReplicasAtCap})
			return
		}
		// The previous replica has to be running and past its startup first.
		if int64(len(pods)) < h.CurrentReplicas {
			return
		}
		for i := range pods {
			if pods[i].Initializing {
				return
			}
		}
		if h.NoRoom {
			e.note(Note{Code: NoteClusterFull})
			return
		}
		now, helps := e.replicasHelp(pods)
		if !helps {
			e.note(Note{Code: NoteReplicasNoHelp})
			return
		}
		if e.heldFor("hpa/raise", e.cappedSince, e.cfg.ScaleUpAfter) {
			e.action = HPARaise
			if e.next.scaleOut.pods == 0 {
				e.next.scaleOut = now
			}
		}

	case h.MaxReplicas > h.OriginalMax && h.CurrentReplicas <= h.OriginalMax:
		if e.heldFor("hpa/restore", e.now, e.cfg.ScaleDownAfter) {
			e.action = HPARestore
			e.next.scaleOut = scaleOut{}
		}
	}
}

// replicasHelp returns the present scale and whether adding replicas has lowered the
// usage per pod so far. Load that does not spread over more pods, such as background
// work in every pod, would otherwise fill the cluster without helping anyone.
func (e *evaluation) replicasHelp(pods []Pod) (scaleOut, bool) {
	var now scaleOut
	var limit int64
	limited := true
	for i := range pods {
		p := &pods[i]
		if p.SampleTime.IsZero() || e.now.Sub(p.SampleTime) > e.cfg.MaxSampleAge {
			continue
		}
		now.pods++
		for j := range p.Containers {
			c := &p.Containers[j]
			now.usage += c.Usage[CPU]
			limit += c.Current[CPU].Limit
			limited = limited && c.Current[CPU].Limit > 0
		}
	}
	throttled := limited && !below(now.usage, limit, throttledPercent)
	if now.pods > 0 {
		now.usage /= now.pods
	}
	start := e.prev.scaleOut
	if start.pods == 0 || below(now.pods, start.pods, judgeReplicasPercent) {
		return now, true // Too few new replicas to tell.
	}
	helped := !above(now.usage, start.usage, helpedPercent)
	if !helped && !throttled && !above(now.usage, start.usage, loadGrewPercent) {
		return now, false
	}
	e.next.scaleOut = now
	return now, true
}

// ceiling is the most the container's request may be, given the node, the optional caps
// and what the pod's other containers have.
func (e *evaluation) ceiling(p *Pod, c *Container, r Resource) int64 {
	limit := int64(math.MaxInt64)
	if budget, ok := e.cfg.MaxPerPod[r]; ok {
		for i := range p.Containers {
			if o := &p.Containers[i]; o.Name != c.Name {
				budget -= o.Current[r].Request
			}
		}
		limit = budget
	}
	if f := e.cfg.MaxGrowthFactor; f > 0 {
		limit = min(limit, mulDivCeil(c.Base[r].Request, f, 1))
	}
	return min(limit, e.nodeCeiling(p, c, r))
}

// nodeCeiling is the largest request the container's node has room for.
func (e *evaluation) nodeCeiling(p *Pod, c *Container, r Resource) int64 {
	free, ok := e.free[p.Node][r]
	if !ok {
		return math.MaxInt64
	}
	free -= e.reserve(p.Node, r)
	request := c.Current[r].Request
	if r == CPU && free < request/minNodeShare {
		return request
	}
	return request + max(free, 0)
}

// reserve is the part of the node that growing pods may not use.
func (e *evaluation) reserve(node string, r Resource) int64 {
	return mulDivCeil(e.size[node][r], e.cfg.NodeReservePercent, 100)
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
	from := c.Current[r]
	if want <= from.Request || p.ResizePending || !e.managed(c, r) {
		return
	}
	if c.RestartOnResize[r] {
		e.note(Note{Code: NoteRestartPolicy, Container: c.Name, Resource: r})
		return
	}

	to, ceiling := e.target(p, c, r, want)
	if need > ceiling {
		code := NoteAtCap
		if ceiling == e.nodeCeiling(p, c, r) {
			code = NoteNodeFull
		}
		e.note(Note{Code: code, Pod: p.Name, Container: c.Name, Resource: r})
	}
	if to.Request <= from.Request {
		return
	}
	e.apply(p, c, r, to, usage)
}

// target returns the size that asking for want would lead to, and the most the request may be.
func (e *evaluation) target(p *Pod, c *Container, r Resource, want int64) (to Size, ceiling int64) {
	from, base := c.Current[r], c.Base[r]
	limitBudget, budgeted := e.cfg.MaxPerPod[r]
	if !budgeted {
		limitBudget = math.MaxInt64
	}
	for i := range p.Containers {
		if o := &p.Containers[i]; o.Name != c.Name {
			size := o.Current[r]
			if budgeted {
				limitBudget -= max(size.Request, size.Limit)
			}
		}
	}
	ceiling = e.ceiling(p, c, r)
	to = Size{Request: min(roundUp(want, r), ceiling)}
	if to.Request <= from.Request {
		return from, ceiling
	}
	switch {
	case from.Limit == 0:
	case limitEqualsRequest(base, from):
		to.Limit = to.Request
	default:
		// The limit keeps the manifest's ratio, stays within maxPerPod, and never drops.
		limit := min(limitFor(to.Request, base, from, r), limitBudget)
		if free, ok := e.free[p.Node][r]; ok && r == Memory {
			// Memory above the request is not reserved. A larger limit must not let the
			// pod take what the node has promised to others.
			limit = min(limit, from.Request+max(free-e.reserve(p.Node, r), 0))
		}
		to.Limit = max(limit, from.Limit, to.Request)
	}
	return to, ceiling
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
	if r == Memory && c.LearnedMemory > 0 {
		return max(base.Request, c.LearnedMemory) // With less it cannot even start.
	}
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
	if free, ok := e.free[p.Node]; ok {
		free[r] -= to.Request - from.Request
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
