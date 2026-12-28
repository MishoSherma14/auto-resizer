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

func killed(c Container, ago time.Duration) Container {
	c.OOMKilledAt = t0.Add(-ago)
	return c
}

func TestOOMKillRaisesMemoryWithoutMetrics(t *testing.T) {
	c := killed(hotMemory(100*mi, 200*mi, 0), time.Second)
	c.Usage = nil
	w := workload(1, HPA{Exists: true}, c)
	w.Pods[0].SampleTime = time.Time{}
	res := atOnce(config(), w)
	wantAll(t, res, 1, Memory, Size{150 * mi, 300 * mi})
	if !res.Changes[0].OOMKilled {
		t.Fatal("want the change marked")
	}
}

func TestOOMKillIsAnsweredOnce(t *testing.T) {
	w := workload(1, HPA{}, killed(hotMemory(100*mi, 200*mi, 50*mi), time.Second))
	_, st := Evaluate(config(), t0, w, State{})
	res, st := Evaluate(config(), t0.Add(5*time.Second), w, st)
	wantNoChange(t, res)
	w.Pods[0].Containers[0].OOMKilledAt = t0.Add(6 * time.Second)
	res, _ = Evaluate(config(), t0.Add(10*time.Second), w, st)
	wantAll(t, res, 1, Memory, Size{150 * mi, 300 * mi})
}

func TestOldOOMKillIsIgnored(t *testing.T) {
	wantNoChange(t, atOnce(config(), workload(1, HPA{}, killed(hotMemory(100*mi, 200*mi, 50*mi), time.Hour))))
}

func TestOOMKillAndHighUsageGiveOneChange(t *testing.T) {
	w := workload(1, HPA{}, killed(hotMemory(100*mi, 100*mi, 99*mi), time.Second))
	wantAll(t, atOnce(config(), w), 1, Memory, Size{150 * mi, 150 * mi})
}

func TestOOMKillRespectsCap(t *testing.T) {
	c := killed(hotMemory(100*mi, 100*mi, 50*mi), time.Second)
	c.Current = map[Resource]Size{CPU: {Request: 500}, Memory: {400 * mi, 400 * mi}}
	res := atOnce(config(), workload(1, HPA{}, c))
	wantNoChange(t, res)
	if !hasNote(res, NoteAtCap) {
		t.Fatalf("want AtCap, got %+v", res.Notes)
	}
}

// The limit was hit, so it has to grow even when only the request had been optimized.
func TestOOMKillOfOptimizedContainerRaisesLimit(t *testing.T) {
	c := killed(hotMemory(1000*mi, 2000*mi, 100*mi), time.Second)
	c.Current = map[Resource]Size{CPU: {Request: 500}, Memory: {200 * mi, 2000 * mi}}
	wantAll(t, atOnce(config(), workload(1, HPA{}, c)), 1, Memory, Size{1500 * mi, 3000 * mi})
}

func TestMemoryDoesNotShrinkForADayAfterOOMKill(t *testing.T) {
	c := killed(hotMemory(100*mi, 200*mi, 10*mi), time.Second)
	w := own(workload(1, HPA{}, c))
	simulate(config(), w, 23*time.Hour, nil)
	wantSize(t, w, Memory, Size{150 * mi, 300 * mi})
}

// capped is a workload whose pods are at 4x the manifest and still short of CPU.
func capped(n int, h HPA) Workload {
	c := hotCPU(500, 0, 1950)
	c.Current = map[Resource]Size{CPU: {Request: 2000}, Memory: {Request: 256 * mi}}
	return workload(n, h, c)
}

// atMax is an HPA at its maximum, which was 4 originally.
func atMax(current int64) HPA {
	return HPA{Exists: true, AtMax: true, CurrentReplicas: current, MaxReplicas: current, OriginalMax: 4}
}

func hpaConfig() Config {
	cfg := config()
	cfg.MaxReplicasFactor = 2
	return cfg
}

func TestHPAMaxRisesOnlyWhenPodsAreCapped(t *testing.T) {
	res := run(hpaConfig(), capped(4, atMax(4)), 30*time.Second)
	if res.HPA != HPARaise {
		t.Fatalf("want Raise, got %q", res.HPA)
	}
	if res := atOnce(hpaConfig(), capped(4, atMax(4))); res.HPA != "" {
		t.Fatalf("want a wait first, got %q", res.HPA)
	}
	res = atOnce(hpaConfig(), workload(4, atMax(4), hotCPU(500, 0, 800)))
	if len(res.Changes) != 4 || res.HPA != "" {
		t.Fatalf("pods should grow first, got %+v", res)
	}
}

func TestHPAMaxStopsAtFactor(t *testing.T) {
	res := run(hpaConfig(), capped(8, atMax(8)), time.Minute)
	if res.HPA != "" || !hasNote(res, NoteReplicasAtCap) {
		t.Fatalf("got %+v", res)
	}
}

func TestHPAMaxWaitsForThePreviousReplica(t *testing.T) {
	w := capped(4, atMax(5)) // The fifth pod is not running yet.
	if res := run(hpaConfig(), w, 5*time.Minute); res.HPA != "" {
		t.Fatalf("got %q", res.HPA)
	}
	w = capped(5, atMax(5))
	w.Pods[4].Initializing = true
	if res := run(hpaConfig(), w, 5*time.Minute); res.HPA != "" {
		t.Fatalf("got %q", res.HPA)
	}
}

func TestHPAMaxIsLeftAloneWhenDisabled(t *testing.T) {
	if res := run(config(), capped(4, atMax(4)), time.Minute); res.HPA != "" {
		t.Fatalf("got %q", res.HPA)
	}
}

func TestHPAMaxIsRestored(t *testing.T) {
	h := HPA{Exists: true, CurrentReplicas: 3, MaxReplicas: 6, OriginalMax: 4}
	w := workload(3, h, hotCPU(500, 0, 250))
	if res := run(hpaConfig(), w, 30*time.Minute); res.HPA != HPARestore {
		t.Fatalf("want Restore, got %q", res.HPA)
	}
	if res := run(hpaConfig(), w, 29*time.Minute); res.HPA != "" {
		t.Fatalf("too early: %q", res.HPA)
	}
}

func TestHPAChangedElsewhereIsRespected(t *testing.T) {
	h := atMax(4)
	h.ChangedElsewhere = true
	if res := run(hpaConfig(), capped(4, h), 29*time.Minute); res.HPA != "" || !hasNote(res, NoteHPAChangedElsewhere) {
		t.Fatalf("got %+v", res)
	}
	if res := run(hpaConfig(), capped(4, h), 30*time.Minute); res.HPA != HPARelease {
		t.Fatalf("want Release, got %q", res.HPA)
	}
}
