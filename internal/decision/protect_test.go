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

// crash kills the only container n times, 10s apart, starting at start. It applies every
// change and returns the largest request seen and the last result.
func crash(w Workload, st State, start time.Time, n int) (int64, Result, State) {
	var res Result
	c := &w.Pods[0].Containers[0]
	largest := c.Current[Memory].Request
	for i := range n {
		now := start.Add(time.Duration(i) * 10 * time.Second)
		c.OOMStartedAt, c.OOMKilledAt = now, now
		res, st = Evaluate(uncapped(), now, w, st)
		applyChanges(w, res)
		largest = max(largest, c.Current[Memory].Request)
	}
	return largest, res, st
}

func applyChanges(w Workload, res Result) {
	for _, ch := range res.Changes {
		w.Pods[0].container(ch.Container).Current[ch.Resource] = ch.To
	}
}

func crashing() Workload {
	c := hotMemory(48*mi, 64*mi, 0)
	c.Usage = nil
	w := workload(1, HPA{}, c)
	w.Pods[0].SampleTime = time.Time{}
	return w
}

// Seen on Kubernetes 1.35.5: the kubelet reports the resize as done, but the pod's cgroup
// keeps the old limit. Version 0.2.0 reserved a whole node this way.
func TestUselessOOMGrowthIsTakenBack(t *testing.T) {
	w := crashing()
	largest, res, st := crash(w, State{}, t0, 4)
	if largest > 48*mi*4 {
		t.Fatalf("grew to %d Mi", largest/mi)
	}
	if len(res.Changes) != 1 || !res.Changes[0].Reverted || res.Changes[0].To != (Size{48 * mi, 64 * mi}) ||
		!hasNote(res, NoteGrowthNoHelp) {
		t.Fatalf("want the growth taken back, got %+v", res)
	}
	largest, res, _ = crash(w, st, t0.Add(time.Minute), 30)
	if largest != 48*mi || !hasNote(res, NoteGrowthNoHelp) {
		t.Fatalf("want no more growth, got %d Mi, %+v", largest/mi, res)
	}
}

// Seen in the cluster: the third raise helped, but the kill before it was noticed only
// afterwards, and the memory of a container that ran well was taken away.
func TestMemoryOfARunningContainerIsNotTakenBack(t *testing.T) {
	for name, set := range map[string]func(c *Container, now time.Time){
		"the container runs":            func(c *Container, now time.Time) { c.OOMStartedAt, c.Running = now, true },
		"killed one predates the raise": func(c *Container, _ time.Time) { c.OOMStartedAt = t0.Add(19 * time.Second) },
	} {
		w := crashing()
		_, _, st := crash(w, State{}, t0, 3)
		grown := w.Pods[0].Containers[0].Current[Memory]
		now := t0.Add(25 * time.Second)
		c := &w.Pods[0].Containers[0]
		c.OOMKilledAt = now
		set(c, now)
		for range 100 {
			var res Result
			res, st = Evaluate(uncapped(), now, w, st)
			if len(res.Changes) != 0 || hasNote(res, NoteGrowthNoHelp) {
				t.Fatalf("%s: got %+v", name, res)
			}
			now = now.Add(5 * time.Second)
		}
		if c.Current[Memory] != grown {
			t.Fatalf("%s: size changed", name)
		}
	}
}

// A rejected or lost patch must not leave the memory reserved.
func TestTakingBackIsRetried(t *testing.T) {
	w := crashing()
	_, _, st := crash(w, State{}, t0, 4)
	w.Pods[0].Containers[0].Current[Memory] = Size{162 * mi, 216 * mi}
	_, res, _ := crash(w, st, t0.Add(time.Minute), 1)
	wantAll(t, res, 1, Memory, Size{48 * mi, 64 * mi})
}

func TestGrowthIsTakenBackWhileResizeIsPending(t *testing.T) {
	w := crashing()
	_, _, st := crash(w, State{}, t0, 3)
	w.Pods[0].ResizePending = true
	_, res, _ := crash(w, st, t0.Add(time.Minute), 1)
	wantAll(t, res, 1, Memory, Size{48 * mi, 64 * mi})
}

func TestProvenOOMGrowthMayContinue(t *testing.T) {
	w := crashing()
	_, _, st := crash(w, State{}, t0, 3)
	c := &w.Pods[0].Containers[0]
	grown := c.Current[Memory]
	now := t0.Add(time.Minute)
	w.Pods[0].SampleTime = now
	c.Usage = map[Resource]int64{Memory: 100 * mi} // More than the old limit of 64Mi.
	res, st := Evaluate(uncapped(), now, w, st)
	wantNoChange(t, res)
	_, res, _ = crash(w, st, now.Add(10*time.Second), 1)
	if len(res.Changes) != 1 || res.Changes[0].To.Limit <= grown.Limit {
		t.Fatalf("want more growth, got %+v", res)
	}
}

func TestOOMSeriesEndsWhenTheContainerLasts(t *testing.T) {
	w := crashing()
	_, _, st := crash(w, State{}, t0, 3)
	before := w.Pods[0].Containers[0].Current[Memory]
	_, res, _ := crash(w, st, t0.Add(time.Hour), 1)
	if len(res.Changes) != 1 || res.Changes[0].To.Limit <= before.Limit {
		t.Fatalf("want a new series, got %+v", res)
	}
}

func reserved(w Workload, size map[Resource]int64) (Config, Workload) {
	cfg := uncapped()
	cfg.NodeReservePercent = 10
	w.Allocatable = map[string]map[Resource]int64{"n": size}
	return cfg, w
}

func TestGrowthLeavesTheNodeReserve(t *testing.T) {
	cfg, w := reserved(onNode(workload(1, HPA{}, hotCPU(500, 0, 1600)), 700, 0), map[Resource]int64{CPU: 2000})
	res := atOnce(cfg, w)
	wantAll(t, res, 1, CPU, Size{Request: 1000})
	if !hasNote(res, NoteNodeFull) {
		t.Fatalf("want NodeFull, got %+v", res.Notes)
	}
	cfg, w = reserved(onNode(workload(1, HPA{}, hotMemory(100*mi, 0, 95*mi)), 0, 100*mi), map[Resource]int64{Memory: 1000 * mi})
	wantNoChange(t, atOnce(cfg, w))
}

func TestMemoryLimitStaysWithinTheNode(t *testing.T) {
	// The ratio asks for a limit of 1250Mi. 100Mi requested + 300Mi free - 100Mi reserve = 300Mi.
	cfg, w := reserved(onNode(workload(1, HPA{}, hotMemory(100*mi, 1000*mi, 95*mi)), 0, 300*mi), map[Resource]int64{Memory: 1000 * mi})
	wantAll(t, atOnce(cfg, w), 1, Memory, Size{125 * mi, 1000 * mi}) // An existing limit is never lowered.
	cfg, w = reserved(onNode(workload(1, HPA{}, hotMemory(100*mi, 250*mi, 95*mi)), 0, 300*mi), map[Resource]int64{Memory: 1000 * mi})
	wantAll(t, atOnce(cfg, w), 1, Memory, Size{125 * mi, 300 * mi})
}

// full is a workload on a full node, with an HPA whose maximum was 2.
func full(n int, usage int64) Workload {
	h := HPA{Exists: true, AtMax: true, CurrentReplicas: int64(n), MaxReplicas: int64(n), OriginalMax: 2}
	return onNode(workload(n, h, hotCPU(200, 1000, usage)), 0, 0)
}

// raise evaluates the load for a minute and reports whether maxReplicas is raised.
func raise(w Workload, st State, start time.Time) (bool, Result, State) {
	var res Result
	for at := time.Duration(0); at <= time.Minute; at += 15 * time.Second {
		now := start.Add(at)
		if res, st = Evaluate(uncapped(), now, sampleAt(w, now), st); res.HPA == HPARaise {
			return true, res, st
		}
	}
	return false, res, st
}

func TestReplicasThatDoNotHelpAreNotAdded(t *testing.T) {
	raised, _, st := raise(full(2, 300), State{}, t0)
	if !raised {
		t.Fatal("want the first raise")
	}
	raised, res, st := raise(full(3, 300), st, t0.Add(time.Hour))
	if raised || !hasNote(res, NoteReplicasNoHelp) {
		t.Fatalf("a third pod did not help, got %+v", res)
	}
	if raised, _, _ = raise(full(3, 340), st, t0.Add(2*time.Hour)); !raised {
		t.Fatal("the load has grown, want another raise")
	}
}

func TestReplicasThatHelpAreAdded(t *testing.T) {
	_, _, st := raise(full(2, 600), State{}, t0)
	raised, _, st := raise(full(3, 400), st, t0.Add(time.Hour))
	if !raised {
		t.Fatal("usage per pod dropped, want another raise")
	}
	if raised, _, _ = raise(full(4, 300), st, t0.Add(2*time.Hour)); !raised {
		t.Fatal("usage per pod dropped again, want another raise")
	}
}

// Usage at the limit hides how much is needed, so it does not show that replicas are useless.
func TestThrottledPodsMayGetMoreReplicas(t *testing.T) {
	_, _, st := raise(full(2, 1000), State{}, t0)
	if raised, _, _ := raise(full(3, 1000), st, t0.Add(time.Hour)); !raised {
		t.Fatal("want another raise")
	}
}

func TestNoRoomForReplicas(t *testing.T) {
	w := full(2, 300)
	w.HPA.NoRoom = true
	if raised, res, _ := raise(w, State{}, t0); raised || !hasNote(res, NoteClusterFull) {
		t.Fatalf("got %+v", res)
	}
}

// tight has a limit far above its request on a node with little left: raising the request
// is possible, raising the limit is not.
func tight(free int64) Workload {
	c := hotMemory(100*mi, 1024*mi, 0)
	c.Usage = nil
	w := onNode(workload(1, HPA{}, c), 4000, free)
	w.Pods[0].SampleTime = time.Time{}
	return w
}

func TestOOMKillWaitsForRoom(t *testing.T) {
	w := tight(900 * mi)
	largest, res, st := crash(w, State{}, t0, 6)
	if largest != 100*mi || !hasNote(res, NoteNodeFull) || hasNote(res, NoteGrowthNoHelp) {
		t.Fatalf("want nothing raised for lack of room, got %d Mi, %+v", largest/mi, res)
	}
	w.Free["n"][Memory] = 6000 * mi
	res, _ = Evaluate(uncapped(), t0.Add(time.Minute), w, st)
	if len(res.Changes) != 1 || res.Changes[0].To.Limit < 1536*mi || !res.Changes[0].OOMKilled {
		t.Fatalf("want the last kill answered once there is room, got %+v", res)
	}
}

func TestPodWithoutRoomIsRecreatedElsewhere(t *testing.T) {
	w := tight(900 * mi)
	c := &w.Pods[0].Containers[0]
	c.KilledAtStartup, w.Pods[0].Down = true, true
	_, _, st := crash(w, State{}, t0, 5)
	res, st := Evaluate(uncapped(), t0.Add(time.Minute), w, st)
	if len(res.Changes) != 0 || len(res.Recreate) != 1 || res.Recreate[0].To.Limit != 1536*mi || !hasNote(res, NoteNodeFull) {
		t.Fatalf("want a new pod with 1536Mi, got %+v", res)
	}
	w.Free["n"][Memory] = 6000 * mi
	res, _ = Evaluate(uncapped(), t0.Add(70*time.Second), w, st)
	if len(res.Recreate) != 0 || len(res.Changes) != 1 {
		t.Fatalf("want it raised in place once there is room, got %+v", res)
	}
}
