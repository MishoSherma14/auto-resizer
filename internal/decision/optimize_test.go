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

package decision

import (
	"testing"
	"time"
)

func optimizing() Config {
	cfg := config()
	cfg.OptimizeWindow = 24 * time.Hour
	cfg.OptimizeMinimum = map[Resource]int64{CPU: 10, Memory: 32 * mi}
	return cfg
}

// oversized asks for far more than its steady usage of 100m and 200Mi.
func oversized() Container {
	c := container("app", Size{1000, 2000}, Size{2048 * mi, 4096 * mi})
	c.Usage = map[Resource]int64{CPU: 100, Memory: 200 * mi}
	return c
}

// simulate applies every change, evaluating once a minute for d. before is called
// ahead of each evaluation.
func simulate(cfg Config, w *Workload, d time.Duration, before func(time.Duration)) Result {
	var st State
	var all Result
	for at := time.Duration(0); at <= d; at += time.Minute {
		if before != nil {
			before(at)
		}
		now := t0.Add(at)
		var res Result
		res, st = Evaluate(cfg, now, sampleAt(*w, now), st)
		all.Changes = append(all.Changes, res.Changes...)
		all.Notes = append(all.Notes, res.Notes...)
		for _, c := range res.Changes {
			for i := range w.Pods {
				if w.Pods[i].Name == c.Pod {
					w.Pods[i].container(c.Container).Current[c.Resource] = c.To
				}
			}
		}
	}
	return all
}

func own(w Workload) *Workload {
	w.Pods = clonePods(w.Pods)
	return &w
}

func wantSize(t *testing.T, w *Workload, r Resource, want Size) {
	t.Helper()
	for _, p := range w.Pods {
		if got := p.Containers[0].Current[r]; got != want {
			t.Fatalf("%s %s: want %+v, got %+v", p.Name, r, want, got)
		}
	}
}

func TestOptimizeWaitsForFullWindow(t *testing.T) {
	wantNoChange(t, simulate(optimizing(), own(workload(2, HPA{}, oversized())), 23*time.Hour, nil))
}

func TestOptimizeLowersRequestAndKeepsLimit(t *testing.T) {
	w := own(workload(2, HPA{}, oversized()))
	res := simulate(optimizing(), w, 48*time.Hour, nil)
	// The goals are 150m and 300Mi, peak x 1.5; shrinking stops within 10% of them.
	for _, p := range w.Pods {
		cpu, mem := p.Containers[0].Current[CPU], p.Containers[0].Current[Memory]
		if cpu.Request < 150 || cpu.Request > 165 || cpu.Limit != 2000 {
			t.Fatalf("cpu %+v", cpu)
		}
		if mem.Request < 300*mi || mem.Request > 330*mi || mem.Limit != 4096*mi {
			t.Fatalf("memory %+v", mem)
		}
	}
	if first := res.Changes[0]; first.To != (Size{800, 2000}) || first.Goal != 150 {
		t.Fatalf("want one 20%% step towards 150m, got %+v", first)
	}
}

func TestOptimizeOffKeepsManifest(t *testing.T) {
	wantNoChange(t, simulate(config(), own(workload(1, HPA{}, oversized())), 48*time.Hour, nil))
}

// A daily peak sets the size even though the rest of the day is idle.
func TestOptimizeRemembersDailyPeak(t *testing.T) {
	w := own(workload(1, HPA{}, oversized()))
	simulate(optimizing(), w, 72*time.Hour, func(at time.Duration) {
		w.Pods[0].Containers[0].Usage[CPU] = 100
		if at%(24*time.Hour) < 10*time.Minute {
			w.Pods[0].Containers[0].Usage[CPU] = 500
		}
	})
	wantSize(t, w, CPU, Size{750, 2000})
}

func TestOptimizeNeedsHistoryWithoutGaps(t *testing.T) {
	w := own(workload(1, HPA{}, oversized()))
	usage := w.Pods[0].Containers[0].Usage
	wantNoChange(t, simulate(optimizing(), w, 30*time.Hour, func(at time.Duration) {
		w.Pods[0].Containers[0].Usage = usage
		if at > 10*time.Hour && at < 13*time.Hour {
			w.Pods[0].Containers[0].Usage = nil
		}
	}))
}

func TestOptimizeStaysClearOfHPATarget(t *testing.T) {
	hpa := HPA{Exists: true, TargetUtilization: map[Resource]int64{CPU: 40}}
	w := own(workload(2, hpa, oversized()))
	simulate(optimizing(), w, 72*time.Hour, nil)
	wantSize(t, w, CPU, Size{300, 2000}) // 100m is 33%, below the HPA's 40%.
}

func TestOptimizeHonoursMinimum(t *testing.T) {
	c := oversized()
	c.Usage = map[Resource]int64{CPU: 1, Memory: 1 * mi}
	w := own(workload(1, HPA{}, c))
	simulate(optimizing(), w, 72*time.Hour, nil)
	wantSize(t, w, CPU, Size{10, 2000})
	wantSize(t, w, Memory, Size{32 * mi, 4096 * mi})
}

func TestOptimizeSkipsPinnedLimit(t *testing.T) {
	c := container("app", Size{1000, 1000}, Size{1024 * mi, 1024 * mi})
	c.Usage = map[Resource]int64{CPU: 10, Memory: 50 * mi}
	w := own(workload(1, HPA{}, c))
	w.Pods[0].Guaranteed = true
	res := simulate(optimizing(), w, 48*time.Hour, nil)
	wantNoChange(t, res)
	if !hasNote(res, NotePinnedLimit) {
		t.Fatal("want LimitEqualsRequest")
	}
}

func TestOptimizedPodGrowsBackUnderLoad(t *testing.T) {
	w := own(workload(1, HPA{}, oversized()))
	simulate(optimizing(), w, 48*time.Hour, nil)
	w.Pods[0].Containers[0].Usage[CPU] = 800
	for _, c := range run(optimizing(), *w, 30*time.Second).Changes {
		if c.Resource == CPU && c.To == (Size{1000, 2000}) {
			return
		}
	}
	t.Fatal("CPU did not grow back to 1000m")
}

func TestWithoutTimersKeepsHistory(t *testing.T) {
	_, st := Evaluate(optimizing(), t0, workload(1, HPA{}, hotCPU(500, 0, 800)), State{})
	kept := st.WithoutTimers()
	if len(st.since) == 0 || len(kept.since) != 0 || len(kept.peaks) == 0 {
		t.Fatalf("got %+v", kept)
	}
}
