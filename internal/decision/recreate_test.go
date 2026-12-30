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

// hopeless is a pod that raising memory in place did not help. It was killed four times.
func hopeless(atStartup, down bool) (Workload, State) {
	w := crashing()
	w.Pods[0].Containers[0].KilledAtStartup = atStartup
	_, _, st := crash(w, State{}, t0, 4)
	w.Pods[0].Down = down
	return w, st
}

func TestHopelessPodIsProposedForRecreation(t *testing.T) {
	w, st := hopeless(true, true)
	res, _ := Evaluate(uncapped(), t0.Add(time.Minute), w, st)
	if len(res.Recreate) != 1 {
		t.Fatalf("got %+v", res)
	}
	if r := res.Recreate[0]; r.Failed != (Size{48 * mi, 64 * mi}) || r.To != (Size{72 * mi, 96 * mi}) {
		t.Fatalf("got %+v", r)
	}
}

func TestOnlyPodsThatServeNobodyAreRecreated(t *testing.T) {
	w, st := hopeless(true, false)
	if res, _ := Evaluate(uncapped(), t0.Add(time.Minute), w, st); len(res.Recreate) != 0 {
		t.Fatal("a pod that is not down must stay")
	}
	w, st = hopeless(false, true)
	if res, _ := Evaluate(uncapped(), t0.Add(time.Minute), w, st); len(res.Recreate) != 0 {
		t.Fatal("a container that runs for a while can be helped in place")
	}
}

func TestRecreationRespectsCaps(t *testing.T) {
	for name, set := range map[string]func(*Config){
		"maxGrowthFactor": func(c *Config) { c.MaxGrowthFactor = 1 },
		"maxPerPod":       func(c *Config) { c.MaxPerPod = map[Resource]int64{Memory: 80 * mi} },
	} {
		w, st := hopeless(true, true)
		cfg := uncapped()
		set(&cfg)
		res, _ := Evaluate(cfg, t0.Add(time.Minute), w, st)
		if len(res.Recreate) != 1 || res.Recreate[0].To != (Size{}) {
			t.Fatalf("%s: got %+v", name, res.Recreate)
		}
	}
}

func TestLearnedMemoryIsNotTakenAway(t *testing.T) {
	c := hotMemory(48*mi, 64*mi, 10*mi)
	c.Current = map[Resource]Size{CPU: {Request: 500}, Memory: {72 * mi, 96 * mi}}
	c.LearnedMemory = 72 * mi
	wantNoChange(t, run(uncapped(), workload(1, HPA{}, c), 2*time.Hour))
	c.LearnedMemory = 0 // Without it the memory would go back to the manifest's.
	wantAll(t, run(uncapped(), workload(1, HPA{}, c), 30*time.Minute), 1, Memory, Size{58 * mi, 78 * mi})
}
