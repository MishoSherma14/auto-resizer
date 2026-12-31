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

// Package profile remembers what the containers of a Deployment really use, day by day,
// and compares it with the manifest. It does no I/O.
package profile

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalev1 "example.io/auto-resize-controller/api/v1"
	"example.io/auto-resize-controller/internal/decision"
)

const (
	dateLayout = "2006-01-02"

	// cpuWindow: a CPU peak is an average over this time, so that a moment's burst, which
	// a pod may take from idle neighbours, does not count as load.
	cpuWindow = 5 * time.Minute
	// cpuCoverage is how much of the window the samples must span.
	cpuCoverage = 3 * time.Minute

	// learnDays is a full week, as load often follows the days of the week.
	learnDays = 7
	// headroomPercent leaves the peak a fifth below the target: at 80, peak x 1.5.
	headroomPercent = 120
	// oversizedPercent: only a request this far above the suggestion is worth changing.
	oversizedPercent = 150
	// nearLimitPercent of a limit is too close to it.
	nearLimitPercent = 90
	// limitPercent is a new memory limit in percent of what was too little.
	limitPercent = 150

	cpuStep    = 10 // millicores
	memoryStep = 1 << 20
)

// worthwhile is the least that lowering a request must save per pod.
var worthwhile = map[decision.Resource]int64{decision.CPU: 50, decision.Memory: 64 << 20}

// noise is how far usage may exceed a request before it counts as a risk.
var noise = map[decision.Resource]int64{decision.CPU: 20, decision.Memory: 16 << 20}

// Policy is what the ClusterAutoResize object says about profiles.
type Policy struct {
	// Days of history to keep, today excluded.
	Days int
	// Target utilization in percent, per resource.
	Target map[decision.Resource]int64
	// Minimum request to suggest.
	Minimum map[decision.Resource]int64
}

// day holds the peaks of one day. A missing key means that there was no sample.
type day struct {
	peak map[decision.Resource]int64
	// oomLimit is the highest memory limit at which the container was OOMKilled.
	oomLimit int64
}

// window averages the CPU samples of one pod.
type window struct {
	index       int64
	sum, count  int64
	first, last time.Time
}

type container struct {
	days    map[string]*day
	windows map[string]window
	// kills holds the last recorded OOM kill per pod.
	kills map[string]time.Time
}

// Profile is the history of one Deployment.
type Profile struct {
	containers map[string]*container
}

// New returns an empty profile.
func New() *Profile { return &Profile{containers: map[string]*container{}} }

// Load restores the history from what an earlier controller has saved.
func Load(status autoscalev1.WorkloadProfileStatus) *Profile {
	p := New()
	for _, c := range status.Containers {
		for _, saved := range c.History {
			d := p.container(c.Name).day(saved.Date)
			if saved.CPU != nil {
				d.peak[decision.CPU] = saved.CPU.MilliValue()
			}
			if saved.Memory != nil {
				d.peak[decision.Memory] = saved.Memory.Value()
			}
			if saved.OOMKilledAt != nil {
				d.oomLimit = saved.OOMKilledAt.Value()
			}
		}
	}
	return p
}

func (p *Profile) container(name string) *container {
	c := p.containers[name]
	if c == nil {
		c = &container{days: map[string]*day{}, windows: map[string]window{}, kills: map[string]time.Time{}}
		p.containers[name] = c
	}
	return c
}

func (c *container) day(date string) *day {
	d := c.days[date]
	if d == nil {
		d = &day{peak: map[decision.Resource]int64{}}
		c.days[date] = d
	}
	return d
}

func (d *day) add(r decision.Resource, used int64) {
	if old, ok := d.peak[r]; !ok || used > old {
		d.peak[r] = used
	}
}

// Observe records the present usage of all pods of the Deployment. It may be called with
// the same samples more than once.
func (p *Profile) Observe(now time.Time, pods []decision.Pod) {
	present := map[string]bool{}
	for i := range pods {
		pod := &pods[i]
		present[pod.Name] = true
		for j := range pod.Containers {
			from := &pod.Containers[j]
			c := p.container(from.Name)
			c.observeOOM(now, pod.Name, from)
			if pod.SampleTime.IsZero() {
				continue
			}
			if used, ok := from.Usage[decision.Memory]; ok {
				c.day(date(pod.SampleTime)).add(decision.Memory, used)
			}
			// The CPU used while starting says nothing about the load.
			if used, ok := from.Usage[decision.CPU]; ok && !pod.Initializing {
				c.observeCPU(pod.Name, pod.SampleTime, used)
			}
		}
	}
	for _, c := range p.containers {
		maps.DeleteFunc(c.windows, func(name string, _ window) bool { return !present[name] })
		maps.DeleteFunc(c.kills, func(name string, _ time.Time) bool { return !present[name] })
	}
}

func (c *container) observeCPU(pod string, at time.Time, used int64) {
	index := at.UnixNano() / int64(cpuWindow)
	w, ok := c.windows[pod]
	if ok && w.index != index {
		if w.last.Sub(w.first) >= cpuCoverage {
			c.day(date(w.last)).add(decision.CPU, w.sum/w.count)
		}
		ok = false
	}
	if !ok {
		w = window{index: index, first: at}
	}
	if !at.After(w.last) {
		return // Seen before.
	}
	w.sum, w.count, w.last = w.sum+used, w.count+1, at
	c.windows[pod] = w
}

// observeOOM notes the limit a kill happened at. Only a recent kill counts: the limit may
// have been raised since an older one.
func (c *container) observeOOM(now time.Time, pod string, from *decision.Container) {
	at := from.OOMKilledAt
	if at.IsZero() || !at.After(c.kills[pod]) {
		return
	}
	c.kills[pod] = at
	if now.Sub(at) > time.Minute {
		return
	}
	d := c.day(date(at))
	d.oomLimit = max(d.oomLimit, from.Current[decision.Memory].Limit, 1)
}

func date(t time.Time) string { return t.UTC().Format(dateLayout) }

// Prune drops the days that are older than the policy keeps.
func (p *Profile) Prune(now time.Time, days int) {
	oldest := date(now.AddDate(0, 0, -days))
	for _, c := range p.containers {
		maps.DeleteFunc(c.days, func(d string, _ *day) bool { return d < oldest })
	}
}

// Peak is the highest usage in the history.
func (p *Profile) Peak(name string, r decision.Resource) (int64, bool) {
	var peak int64
	var known bool
	if c := p.containers[name]; c != nil {
		for _, d := range c.days {
			if v, ok := d.peak[r]; ok {
				peak, known = max(peak, v), true
			}
		}
	}
	return peak, known
}

// Status compares the history with the manifest of the Deployment's newest ReplicaSet.
func (p *Profile) Status(now time.Time, policy Policy, manifest []decision.Container) autoscalev1.WorkloadProfileStatus {
	var out autoscalev1.WorkloadProfileStatus
	today, observed := date(now), map[string]bool{}
	for _, m := range manifest {
		if c := p.containers[m.Name]; c != nil {
			for d, seen := range c.days {
				if d != today && len(seen.peak) > 0 {
					observed[d] = true
				}
			}
		}
	}
	out.DaysObserved = int32(len(observed))
	learned := len(observed) >= min(learnDays, policy.Days)

	var cpu, memory total
	for _, m := range manifest {
		c := autoscalev1.ContainerProfile{
			Name:   m.Name,
			CPU:    p.judge(decision.CPU, m, policy, learned),
			Memory: p.judge(decision.Memory, m, policy, learned),
		}
		if h := p.containers[m.Name]; h != nil {
			for _, d := range slices.Sorted(maps.Keys(h.days)) {
				c.History = append(c.History, h.days[d].saved(d))
			}
		}
		cpu.add(c.CPU)
		memory.add(c.Memory)
		out.Verdict = worse(out.Verdict, worse(c.CPU.Verdict, c.Memory.Verdict))
		out.Containers = append(out.Containers, c)
	}
	out.CPU, out.Memory = cpu.summary(decision.CPU), memory.summary(decision.Memory)
	return out
}

func (d *day) saved(date string) autoscalev1.DailyPeak {
	out := autoscalev1.DailyPeak{Date: date}
	if v, ok := d.peak[decision.CPU]; ok {
		out.CPU = quantity(decision.CPU, v)
	}
	if v, ok := d.peak[decision.Memory]; ok {
		out.Memory = quantity(decision.Memory, v)
	}
	if d.oomLimit > 0 {
		out.OOMKilledAt = quantity(decision.Memory, d.oomLimit)
	}
	return out
}

func (p *Profile) judge(r decision.Resource, m decision.Container, policy Policy, learned bool) autoscalev1.ResourceProfile {
	size := m.Base[r]
	peak, known := p.Peak(m.Name, r)
	var out autoscalev1.ResourceProfile
	if size.Request > 0 {
		out.Request = quantity(r, size.Request)
	}
	if size.Limit > 0 {
		out.Limit = quantity(r, size.Limit)
	}
	if known {
		out.Peak = quantity(r, peak)
	}
	goal := roundUp(r, max(percent(peak, headroomPercent, policy.Target[r]), policy.Minimum[r]))
	raised := max(goal, size.Request)
	var oomLimit int64
	if c := p.containers[m.Name]; r == decision.Memory && c != nil {
		for _, d := range c.days {
			oomLimit = max(oomLimit, d.oomLimit)
		}
	}

	switch {
	case oomLimit > 0 && oomLimit >= size.Limit: // Otherwise the manifest was raised since.
		out.Verdict, out.Message = autoscalev1.VerdictRisk, "OOMKilled"
		if size.Limit > 0 {
			limit := roundUp(r, percent(oomLimit, limitPercent, 100))
			out.Message = fmt.Sprintf("OOMKilled at a limit of %s", quantity(r, oomLimit))
			out.SuggestedLimit = quantity(r, limit)
			raised = max(raised, roundUp(r, percent(size.Request, limit, size.Limit)))
		}
		out.Suggested = quantity(r, raised)
	case !known && size.Request <= 0:
		out.Verdict = autoscalev1.VerdictNoRequest
	case !known:
		out.Verdict = autoscalev1.VerdictLearning
		out.Suggested = quantity(r, size.Request)
	case size.Limit > 0 && peak >= percent(size.Limit, nearLimitPercent, 100):
		out.Verdict = autoscalev1.VerdictRisk
		out.Message = "usage reaches the limit, the need may be higher than the peak"
		out.Suggested = quantity(r, raised)
		out.SuggestedLimit = quantity(r, roundUp(r, percent(max(peak, size.Limit), limitPercent, 100)))
	case size.Request <= 0:
		out.Verdict = autoscalev1.VerdictNoRequest
		out.Suggested = quantity(r, goal)
	case peak > size.Request+noise[r]:
		out.Verdict, out.Message = autoscalev1.VerdictRisk, "usage exceeds the request"
		out.Suggested = quantity(r, raised)
	case !learned:
		out.Verdict = autoscalev1.VerdictLearning
		out.Suggested = quantity(r, size.Request)
	case size.Request >= percent(goal, oversizedPercent, 100) && size.Request-goal >= worthwhile[r]:
		out.Verdict = autoscalev1.VerdictOversized
		out.Suggested = quantity(r, goal)
	default:
		out.Verdict = autoscalev1.VerdictOK
		out.Suggested = quantity(r, size.Request)
	}

	// The API server refuses a request above the limit.
	limit := size.Limit
	if out.SuggestedLimit != nil {
		limit = value(r, out.SuggestedLimit)
	}
	if limit > 0 && out.Suggested != nil && value(r, out.Suggested) > limit {
		out.SuggestedLimit = out.Suggested
	}
	return out
}

// total sums a resource over containers. A value that one container lacks is left out of
// the sum, unless all lack it.
type total struct{ request, peak, suggested *int64 }

func (t *total) add(p autoscalev1.ResourceProfile) {
	for _, v := range []struct {
		sum **int64
		q   *resource.Quantity
	}{{&t.request, p.Request}, {&t.peak, p.Peak}, {&t.suggested, p.Suggested}} {
		if v.q == nil {
			continue
		}
		if *v.sum == nil {
			*v.sum = new(int64)
		}
		**v.sum += v.q.MilliValue()
	}
}

func (t *total) summary(r decision.Resource) autoscalev1.ResourceSummary {
	q := func(milli *int64) *resource.Quantity {
		switch {
		case milli == nil:
			return nil
		case r == decision.CPU:
			return quantity(r, *milli)
		}
		return quantity(r, roundUp(r, *milli/1000))
	}
	return autoscalev1.ResourceSummary{Request: q(t.request), Peak: q(t.peak), Suggested: q(t.suggested)}
}

// worse returns the verdict that needs attention first.
func worse(a, b autoscalev1.Verdict) autoscalev1.Verdict {
	order := []autoscalev1.Verdict{
		autoscalev1.VerdictRisk, autoscalev1.VerdictNoRequest, autoscalev1.VerdictOversized,
		autoscalev1.VerdictLearning, autoscalev1.VerdictOK,
	}
	for _, v := range order {
		if a == v || b == v {
			return v
		}
	}
	return ""
}

func quantity(r decision.Resource, v int64) *resource.Quantity {
	if r == decision.CPU {
		return resource.NewMilliQuantity(v, resource.DecimalSI)
	}
	return resource.NewQuantity(v, resource.BinarySI)
}

func value(r decision.Resource, q *resource.Quantity) int64 {
	if r == decision.CPU {
		return q.MilliValue()
	}
	return q.Value()
}

func roundUp(r decision.Resource, v int64) int64 {
	step := int64(cpuStep)
	if r == decision.Memory {
		step = memoryStep
	}
	return (v + step - 1) / step * step
}

// percent returns v*p/of, rounded up. Usage is far below what a float64 holds exactly.
func percent(v, p, of int64) int64 {
	return int64(math.Ceil(float64(v) * float64(p) / float64(of)))
}
