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
	"fmt"
	"maps"
	"testing"
	"time"
)

const mi = int64(1 << 20)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func config() Config {
	return Config{
		TargetUtilization: 80,
		ScaleUpAfter:      30 * time.Second,
		ScaleDownAfter:    30 * time.Minute,
		MaxPerPod:         map[Resource]int64{CPU: 4000, Memory: 8192 * mi},
		MaxGrowthFactor:   4,
		MaxSampleAge:      2 * time.Minute,
	}
}

// container has manifest and current size equal, and idles at 50%.
func container(name string, cpu, mem Size) Container {
	return Container{
		Name:    name,
		Base:    map[Resource]Size{CPU: cpu, Memory: mem},
		Current: map[Resource]Size{CPU: cpu, Memory: mem},
		Usage:   map[Resource]int64{CPU: cpu.Request / 2, Memory: mem.Request / 2},
	}
}

func workload(n int, hpa HPA, cs ...Container) Workload {
	w := Workload{HPA: hpa}
	for i := range n {
		p := Pod{Name: fmt.Sprintf("p%d", i), SampleTime: t0}
		for _, c := range cs {
			usage := map[Resource]int64{}
			maps.Copy(usage, c.Usage)
			c.Usage = usage
			p.Containers = append(p.Containers, c)
		}
		w.Pods = append(w.Pods, p)
	}
	return w
}

func sampleAt(w Workload, at time.Time) Workload {
	w.Pods = append([]Pod(nil), w.Pods...)
	for i := range w.Pods {
		w.Pods[i].SampleTime = at
	}
	return w
}

// run evaluates the same load every 15s for d and returns the last result.
func run(cfg Config, w Workload, d time.Duration) Result {
	var res Result
	var st State
	for at := time.Duration(0); at <= d; at += 15 * time.Second {
		now := t0.Add(at)
		res, st = Evaluate(cfg, now, sampleAt(w, now), st)
		if at < d && len(res.Changes) > 0 {
			panic(fmt.Sprintf("changed too early, after %s: %+v", at, res.Changes))
		}
	}
	return res
}

func hasNote(r Result, code NoteCode) bool {
	for _, n := range r.Notes {
		if n.Code == code {
			return true
		}
	}
	return false
}

func wantNoChange(t *testing.T, r Result) {
	t.Helper()
	if len(r.Changes) != 0 {
		t.Fatalf("want no change, got %+v", r.Changes)
	}
}

func wantAll(t *testing.T, r Result, n int, res Resource, to Size) {
	t.Helper()
	if len(r.Changes) != n {
		t.Fatalf("want %d changes, got %+v", n, r.Changes)
	}
	for _, c := range r.Changes {
		if c.Resource != res || c.To != to {
			t.Fatalf("want %s %+v, got %+v", res, to, c)
		}
	}
}

func hotCPU(request, limit, usage int64) Container {
	c := container("app", Size{request, limit}, Size{Request: 256 * mi})
	c.Usage[CPU] = usage
	return c
}

// The example from the spec: 4 pods, request 500m, each using 800m, HPA at max.
func TestSpecExample(t *testing.T) {
	w := workload(4, HPA{Exists: true, AtMax: true}, hotCPU(500, 0, 800))
	wantAll(t, run(config(), w, 30*time.Second), 4, CPU, Size{Request: 1000})
}

func TestCPUBelowHPAMaxIsLeftToHPA(t *testing.T) {
	w := workload(3, HPA{Exists: true}, hotCPU(500, 0, 800))
	wantNoChange(t, run(config(), w, 10*time.Minute))
}

func TestCPUTimerStartsWhenHPAReachesMax(t *testing.T) {
	w := workload(4, HPA{Exists: true}, hotCPU(500, 0, 800))
	_, st := Evaluate(config(), t0, w, State{})
	w.HPA.AtMax = true
	res, _ := Evaluate(config(), t0.Add(time.Minute), sampleAt(w, t0.Add(time.Minute)), st)
	wantNoChange(t, res)
}

func TestCPUWithoutHPA(t *testing.T) {
	wantAll(t, run(config(), workload(1, HPA{}, hotCPU(500, 0, 800)), 30*time.Second), 1, CPU, Size{Request: 1000})
}

func TestCPUExactlyAtTargetIsNotHot(t *testing.T) {
	wantNoChange(t, run(config(), workload(1, HPA{}, hotCPU(500, 0, 400)), 5*time.Minute))
}

func TestCPUTimerRestartsWhenLoadDips(t *testing.T) {
	cfg := config()
	hot, cool := workload(1, HPA{}, hotCPU(500, 0, 800)), workload(1, HPA{}, hotCPU(500, 0, 300))
	var st State
	for i, w := range []Workload{hot, cool, hot, hot} {
		now := t0.Add(time.Duration(i) * 15 * time.Second)
		var res Result
		res, st = Evaluate(cfg, now, sampleAt(w, now), st)
		wantNoChange(t, res)
	}
}

// Re-reading one sample is not evidence that the load lasted.
func TestRepeatedSampleDoesNotAdvanceTimer(t *testing.T) {
	w := workload(1, HPA{}, hotCPU(500, 0, 800))
	_, st := Evaluate(config(), t0, w, State{})
	res, _ := Evaluate(config(), t0.Add(45*time.Second), w, st)
	wantNoChange(t, res)
}

func TestCPULimitGrowsWithRequest(t *testing.T) {
	wantAll(t, run(config(), workload(1, HPA{}, hotCPU(500, 750, 720)), 30*time.Second), 1, CPU, Size{900, 1350})
}

func TestCPULimitIsClampedToMaxPerPod(t *testing.T) {
	// The ratio asks for 8000m; the pod maximum is 4000m.
	wantAll(t, run(config(), workload(1, HPA{}, hotCPU(500, 4000, 800)), 30*time.Second), 1, CPU, Size{1000, 4000})
}

func TestGrowthFactorCap(t *testing.T) {
	res := run(config(), workload(1, HPA{}, hotCPU(500, 0, 3000)), 30*time.Second)
	wantAll(t, res, 1, CPU, Size{Request: 2000})
	if !hasNote(res, NoteAtCap) {
		t.Fatalf("want AtCap, got %+v", res.Notes)
	}
}

func TestMaxPerPodCountsAllContainers(t *testing.T) {
	side := container("side", Size{Request: 1500}, Size{Request: 256 * mi})
	res := run(config(), workload(1, HPA{}, hotCPU(1500, 0, 3000), side), 30*time.Second)
	wantAll(t, res, 1, CPU, Size{Request: 2500})
	if !hasNote(res, NoteAtCap) {
		t.Fatalf("want AtCap, got %+v", res.Notes)
	}
}

func TestPodAlreadyAtCapIsNotShrunkOrGrown(t *testing.T) {
	res := run(config(), workload(1, HPA{}, hotCPU(6000, 0, 5900)), 30*time.Second)
	wantNoChange(t, res)
	if !hasNote(res, NoteAtCap) {
		t.Fatalf("want AtCap, got %+v", res.Notes)
	}
}

func hotMemory(request, limit, usage int64) Container {
	c := container("app", Size{Request: 500}, Size{request, limit})
	c.Usage[Memory] = usage
	return c
}

func TestMemoryGrowsAtOnceEvenBelowHPAMax(t *testing.T) {
	w := workload(2, HPA{Exists: true}, hotMemory(1000*mi, 1000*mi, 900*mi))
	res, _ := Evaluate(config(), t0, w, State{})
	wantAll(t, res, 2, Memory, Size{1250 * mi, 1250 * mi})
}

func TestMemoryIsDecidedPerPod(t *testing.T) {
	w := workload(3, HPA{}, hotMemory(1000*mi, 0, 500*mi))
	w.Pods[1].Containers[0].Usage[Memory] = 1600 * mi
	res, _ := Evaluate(config(), t0, w, State{})
	wantAll(t, res, 1, Memory, Size{Request: 2000 * mi})
	if res.Changes[0].Pod != "p1" {
		t.Fatalf("wrong pod: %+v", res.Changes[0])
	}
}

func TestMemoryLeakStopsAtCap(t *testing.T) {
	w := workload(1, HPA{}, hotMemory(256*mi, 256*mi, 250*mi))
	var st State
	var res Result
	for i := range 50 {
		now := t0.Add(time.Duration(i) * 15 * time.Second)
		res, st = Evaluate(config(), now, sampleAt(w, now), st)
		for _, c := range res.Changes {
			w.Pods[0].Containers[0].Current[Memory] = c.To
			w.Pods[0].Containers[0].Usage[Memory] = c.To.Request * 95 / 100
		}
	}
	if got := w.Pods[0].Containers[0].Current[Memory]; got != (Size{1024 * mi, 1024 * mi}) {
		t.Fatalf("want growth to stop at 4x256Mi, got %+v", got)
	}
	if !hasNote(res, NoteAtCap) {
		t.Fatalf("want AtCap, got %+v", res.Notes)
	}
}

func TestMissingMetricsAreNotZero(t *testing.T) {
	grown := hotCPU(500, 0, 0)
	grown.Current = map[Resource]Size{CPU: {Request: 2000}, Memory: {Request: 1024 * mi}}
	grown.Usage = map[Resource]int64{}
	wantNoChange(t, run(config(), workload(2, HPA{}, grown), 2*time.Hour))
}

func TestStaleMetricsAreIgnored(t *testing.T) {
	w := workload(1, HPA{}, hotMemory(1000*mi, 0, 900*mi))
	res, _ := Evaluate(config(), t0.Add(3*time.Minute), w, State{})
	wantNoChange(t, res)
	if !hasNote(res, NoteNoMetrics) {
		t.Fatalf("want NoFreshMetrics, got %+v", res.Notes)
	}
}

func TestPodWithoutMetricsDoesNotDiluteAverage(t *testing.T) {
	w := workload(4, HPA{Exists: true, AtMax: true}, hotCPU(500, 0, 800))
	delete(w.Pods[3].Containers[0].Usage, CPU)
	wantAll(t, run(config(), w, 30*time.Second), 4, CPU, Size{Request: 1000})
}

func TestInitializingPodIsLeftOutOfCPU(t *testing.T) {
	w := workload(1, HPA{}, hotCPU(500, 0, 800))
	w.Pods[0].Initializing = true
	wantNoChange(t, run(config(), w, 5*time.Minute))
}

func grownIdle(cpu, mem int64) Container {
	c := container("app", Size{500, 1000}, Size{256 * mi, 512 * mi})
	c.Current = map[Resource]Size{CPU: {cpu, 2 * cpu}, Memory: {mem, 2 * mem}}
	c.Usage = map[Resource]int64{CPU: 50, Memory: 40 * mi}
	return c
}

func TestShrinkOneStepAfterThirtyMinutes(t *testing.T) {
	res := run(config(), workload(1, HPA{}, grownIdle(1000, 1000*mi)), 30*time.Minute)
	if len(res.Changes) != 2 || res.Changes[0].To != (Size{800, 1600}) || res.Changes[1].To != (Size{800 * mi, 1600 * mi}) {
		t.Fatalf("got %+v", res.Changes)
	}
}

func TestShrinkStopsAtManifest(t *testing.T) {
	res := run(config(), workload(1, HPA{}, grownIdle(550, 256*mi)), 30*time.Minute)
	wantAll(t, res, 1, CPU, Size{500, 1000})
	wantNoChange(t, run(config(), workload(1, HPA{}, grownIdle(500, 256*mi)), 2*time.Hour))
}

func TestCPUShrinkNeedsMetricsFromEveryPod(t *testing.T) {
	w := workload(2, HPA{}, grownIdle(1000, 256*mi))
	delete(w.Pods[1].Containers[0].Usage, CPU)
	wantNoChange(t, run(config(), w, time.Hour))
}

func TestCPUShrinkRespectsBusiestPod(t *testing.T) {
	w := workload(4, HPA{}, grownIdle(1000, 256*mi))
	w.Pods[0].Containers[0].Usage[CPU] = 720
	wantAll(t, run(config(), w, 30*time.Minute), 4, CPU, Size{900, 1800})
}

func TestGuaranteedStaysGuaranteed(t *testing.T) {
	w := workload(1, HPA{}, container("app", Size{500, 500}, Size{256 * mi, 256 * mi}))
	w.Pods[0].Guaranteed = true
	w.Pods[0].Containers[0].Usage[CPU] = 480
	wantAll(t, run(config(), w, 30*time.Second), 1, CPU, Size{600, 600})
}

func TestBurstableNeverBecomesGuaranteed(t *testing.T) {
	// Memory has request == limit already, and CPU grows until it meets its limit.
	cfg := config()
	cfg.MaxGrowthFactor = 100
	w := workload(1, HPA{}, container("app", Size{2000, 4000}, Size{256 * mi, 256 * mi}))
	w.Pods[0].Containers[0].Usage[CPU] = 3900
	wantAll(t, run(cfg, w, 30*time.Second), 1, CPU, Size{3999, 4000})
}

func TestNoManifestRequest(t *testing.T) {
	c := hotCPU(0, 0, 800)
	res := run(config(), workload(1, HPA{}, c), time.Minute)
	wantNoChange(t, res)
	if !hasNote(res, NoteNoBase) {
		t.Fatalf("want NoManifestRequest, got %+v", res.Notes)
	}
}

func TestRestartPolicyIsNotTriggered(t *testing.T) {
	c := hotMemory(1000*mi, 0, 900*mi)
	c.RestartOnResize = map[Resource]bool{Memory: true}
	res, _ := Evaluate(config(), t0, workload(1, HPA{}, c), State{})
	wantNoChange(t, res)
	if !hasNote(res, NoteRestartPolicy) {
		t.Fatalf("want ResizeWouldRestart, got %+v", res.Notes)
	}
}

func TestPendingResizeIsNotGrownFurther(t *testing.T) {
	w := workload(1, HPA{}, hotMemory(1000*mi, 0, 900*mi))
	w.Pods[0].ResizePending = true
	res, _ := Evaluate(config(), t0, w, State{})
	wantNoChange(t, res)
	if !hasNote(res, NoteResizePending) {
		t.Fatalf("want ResizePending, got %+v", res.Notes)
	}
}

func TestEvaluateDoesNotModifyInput(t *testing.T) {
	w := workload(1, HPA{}, hotMemory(1000*mi, 0, 900*mi))
	Evaluate(config(), t0, w, State{})
	if got := w.Pods[0].Containers[0].Current[Memory].Request; got != 1000*mi {
		t.Fatalf("input modified: %d", got)
	}
}

// A request that grew until it met its limit must not drag the limit below the manifest.
func TestShrinkKeepsManifestLimit(t *testing.T) {
	side := container("side", Size{Request: 100}, Size{Request: 64 * mi})
	c := container("app", Size{500, 1000}, Size{Request: 256 * mi})
	c.Current = map[Resource]Size{CPU: {600, 1000}, Memory: {Request: 256 * mi}}
	c.Base = map[Resource]Size{CPU: {500, 1000}, Memory: {Request: 256 * mi}}
	c.Usage[CPU] = 10
	wantAll(t, run(config(), workload(1, HPA{}, c, side), 30*time.Minute), 1, CPU, Size{500, 1000})
	c.Current = map[Resource]Size{CPU: {4000, 4000}, Memory: {Request: 256 * mi}}
	wantAll(t, run(config(), workload(1, HPA{}, c, side), 30*time.Minute), 1, CPU, Size{3200, 4000})
}
