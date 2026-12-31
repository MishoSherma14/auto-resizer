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

package profile

import (
	"testing"
	"time"

	autoscalev1 "example.io/auto-resize-controller/api/v1"
	"example.io/auto-resize-controller/internal/decision"
)

const (
	app = "app"
	mi  = int64(1) << 20
)

var (
	start  = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	policy = Policy{
		Days:    14,
		Target:  map[decision.Resource]int64{decision.CPU: 80, decision.Memory: 80},
		Minimum: map[decision.Resource]int64{decision.CPU: 10, decision.Memory: 32 * mi},
	}
)

func pod(name string, at time.Time, cpu, memory int64) decision.Pod {
	return decision.Pod{Name: name, SampleTime: at, Containers: []decision.Container{{
		Name: app, Usage: map[decision.Resource]int64{decision.CPU: cpu, decision.Memory: memory},
	}}}
}

// observe feeds a sample every 15 seconds.
func observe(p *Profile, from time.Time, d time.Duration, cpu, memory int64) {
	for at := from; at.Before(from.Add(d)); at = at.Add(15 * time.Second) {
		p.Observe(at, []decision.Pod{pod("a", at, cpu, memory)})
	}
}

func manifest(cpuRequest, cpuLimit, memoryRequest, memoryLimit int64) []decision.Container {
	return []decision.Container{{Name: app, Base: map[decision.Resource]decision.Size{
		decision.CPU:    {Request: cpuRequest, Limit: cpuLimit},
		decision.Memory: {Request: memoryRequest, Limit: memoryLimit},
	}}}
}

// week returns a profile of eight days with the same peaks, and the time after it.
func week(cpu, memory int64) (*Profile, time.Time) {
	p := New()
	for d := range 8 {
		observe(p, start.AddDate(0, 0, d), 11*time.Minute, cpu, memory)
	}
	return p, start.AddDate(0, 0, 7).Add(time.Hour)
}

func TestVerdicts(t *testing.T) {
	const (
		none      = "<nil>"
		ok        = autoscalev1.VerdictOK
		risk      = autoscalev1.VerdictRisk
		oversized = autoscalev1.VerdictOversized
		noRequest = autoscalev1.VerdictNoRequest
		m300      = "300Mi"
		c230      = "230m"
		c300      = "300m"
	)
	for _, tc := range []struct {
		name              string
		cpu, memory       int64
		manifest          []decision.Container
		verdict           autoscalev1.Verdict
		cpuGoal, cpuLimit string
		memGoal, memLimit string
		cpuSays, memSays  autoscalev1.Verdict
		hpaTarget         int64
	}{
		{name: "fits", cpu: 200, memory: 200 * mi, manifest: manifest(300, 0, 300*mi, 400*mi),
			verdict: ok, cpuSays: ok, memSays: ok, cpuGoal: c300, cpuLimit: none, memGoal: m300, memLimit: none},
		{name: "load was underestimated", cpu: 1400, memory: 200 * mi, manifest: manifest(500, 0, 300*mi, 400*mi),
			verdict: risk, cpuSays: risk, memSays: ok, cpuGoal: "2100m", cpuLimit: none, memGoal: m300, memLimit: none},
		{name: "far too large", cpu: 150, memory: 100 * mi, manifest: manifest(2000, 4000, 1024*mi, 1024*mi),
			verdict: oversized, cpuSays: oversized, memSays: oversized, cpuGoal: c230, cpuLimit: none, memGoal: "150Mi", memLimit: none},
		{name: "savings too small to matter", cpu: 5, memory: 10 * mi, manifest: manifest(50, 0, 64*mi, 0),
			verdict: ok, cpuSays: ok, memSays: ok, cpuGoal: "50m", cpuLimit: none, memGoal: "64Mi", memLimit: none},
		{name: "slightly over a tiny request", cpu: 25, memory: 10 * mi, manifest: manifest(10, 0, 32*mi, 0),
			verdict: ok, cpuSays: ok, memSays: ok, cpuGoal: "10m", cpuLimit: none, memGoal: "32Mi", memLimit: none},
		{name: "close to the memory limit", cpu: 200, memory: 370 * mi, manifest: manifest(300, 0, 300*mi, 400*mi),
			verdict: risk, cpuSays: ok, memSays: risk, cpuGoal: c300, cpuLimit: none, memGoal: "555Mi", memLimit: "600Mi"},
		{name: "suggested request above the limit", cpu: 150, memory: 200 * mi, manifest: manifest(100, 200, 300*mi, 0),
			verdict: risk, cpuSays: risk, memSays: ok, cpuGoal: c230, cpuLimit: c230, memGoal: m300, memLimit: none},
		{name: "no request", cpu: 200, memory: 200 * mi, manifest: manifest(0, 0, 0, 0),
			verdict: noRequest, cpuSays: noRequest, memSays: noRequest, cpuGoal: c300, cpuLimit: none, memGoal: m300, memLimit: none},
		{name: "HPA with a lower target", cpu: 200, memory: 200 * mi, manifest: manifest(2000, 0, 300*mi, 0), hpaTarget: 50,
			verdict: oversized, cpuSays: oversized, memSays: ok, cpuGoal: "480m", cpuLimit: none, memGoal: m300, memLimit: none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, now := week(tc.cpu, tc.memory)
			policy := policy
			if tc.hpaTarget > 0 {
				policy.Target = map[decision.Resource]int64{decision.CPU: tc.hpaTarget, decision.Memory: 80}
			}
			got := p.Status(now, policy, tc.manifest)
			c := got.Containers[0]
			for _, check := range []struct{ what, got, want string }{
				{"verdict", string(got.Verdict), string(tc.verdict)},
				{"cpu verdict", string(c.CPU.Verdict), string(tc.cpuSays)},
				{"memory verdict", string(c.Memory.Verdict), string(tc.memSays)},
				{"cpu", c.CPU.Suggested.String(), tc.cpuGoal},
				{"cpu limit", c.CPU.SuggestedLimit.String(), tc.cpuLimit},
				{"memory", c.Memory.Suggested.String(), tc.memGoal},
				{"memory limit", c.Memory.SuggestedLimit.String(), tc.memLimit},
			} {
				if check.got != check.want {
					t.Errorf("%s: got %s, want %s", check.what, check.got, check.want)
				}
			}
		})
	}
}

func TestLearningHidesOnlyWhatNeedsHistory(t *testing.T) {
	p := New()
	observe(p, start, time.Hour, 100, 100*mi)
	now := start.Add(time.Hour)
	if got := p.Status(now, policy, manifest(2000, 0, 1024*mi, 0)); got.Verdict != autoscalev1.VerdictLearning || got.DaysObserved != 0 {
		t.Errorf("oversized after an hour: got %s after %d days", got.Verdict, got.DaysObserved)
	}
	if got := p.Status(now, policy, manifest(50, 0, 1024*mi, 0)); got.Verdict != autoscalev1.VerdictRisk {
		t.Errorf("a risk must show at once, got %s", got.Verdict)
	}
}

func TestShortCPUBurstIsNotLoad(t *testing.T) {
	p := New()
	observe(p, start, 2*time.Minute, 100, 0)
	observe(p, start.Add(2*time.Minute), 30*time.Second, 2000, 0)
	observe(p, start.Add(150*time.Second), 5*time.Minute, 100, 0)
	if peak, _ := p.Peak(app, decision.CPU); peak != 290 { // (18*100 + 2*2000) / 20
		t.Errorf("got %d, want the five-minute average 290", peak)
	}
}

func TestRepeatedSampleCountsOnce(t *testing.T) {
	p := New()
	for at := start; at.Before(start.Add(6 * time.Minute)); at = at.Add(5 * time.Second) {
		sample := at.Truncate(time.Minute)
		usage := int64(100)
		if sample.Equal(start) {
			usage = 600
		}
		p.Observe(at, []decision.Pod{pod("a", sample, usage, 0)})
	}
	if peak, _ := p.Peak(app, decision.CPU); peak != 200 {
		t.Errorf("got %d, want 200", peak)
	}
}

func TestOOMKill(t *testing.T) {
	killed := func(at time.Time, limit int64) []decision.Pod {
		return []decision.Pod{{Name: "a", Containers: []decision.Container{{
			Name: app, OOMKilledAt: at,
			Current: map[decision.Resource]decision.Size{decision.Memory: {Request: limit, Limit: limit}},
		}}}}
	}
	p := New()
	p.Observe(start, killed(start, 100*mi))
	// The controller has raised the limit since; the kill is still the old one.
	p.Observe(start.Add(5*time.Second), killed(start, 150*mi))

	got := p.Status(start, policy, manifest(100, 0, 50*mi, 100*mi)).Containers[0].Memory
	if got.Verdict != autoscalev1.VerdictRisk || got.Message != "OOMKilled at a limit of 100Mi" ||
		got.SuggestedLimit.String() != "150Mi" || got.Suggested.String() != "75Mi" {
		t.Errorf("got %+v", got)
	}
	if got := p.Status(start, policy, manifest(100, 0, 50*mi, 200*mi)); got.Verdict == autoscalev1.VerdictRisk {
		t.Error("the manifest was raised since the kill, so it is no longer a risk")
	}

	old := New()
	old.Observe(start, killed(start.Add(-time.Hour), 100*mi))
	if len(old.containers[app].days) != 0 {
		t.Error("the limit at an old kill is unknown")
	}
}

func TestSurvivesSavingAndForgetsOldDays(t *testing.T) {
	p, now := week(700, 300*mi)
	want := manifest(500, 1000, 400*mi, 0)
	saved := p.Status(now, policy, want)
	loaded := Load(saved)
	if peak, ok := loaded.Peak(app, decision.CPU); !ok || peak != 700 {
		t.Errorf("got %d", peak)
	}
	if got := loaded.Status(now, policy, want); got.Verdict != saved.Verdict || got.DaysObserved != 7 {
		t.Errorf("got %s after %d days, want %s after 7", got.Verdict, got.DaysObserved, saved.Verdict)
	}
	loaded.Prune(now.AddDate(0, 0, 10), 14)
	if n := len(loaded.containers[app].days); n != 5 {
		t.Errorf("got %d days, want 5", n)
	}
	loaded.Prune(now.AddDate(0, 0, 30), 14)
	if _, ok := loaded.Peak(app, decision.CPU); ok {
		t.Error("old days still count")
	}
}
