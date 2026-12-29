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

// uncapped is the default policy: only the node limits growth.
func uncapped() Config {
	cfg := config()
	cfg.MaxPerPod, cfg.MaxGrowthFactor, cfg.MaxReplicasFactor = nil, 0, 0
	return cfg
}

func onNode(w Workload, cpu, mem int64) Workload {
	for i := range w.Pods {
		w.Pods[i].Node = "n"
	}
	w.Free = map[string]map[Resource]int64{"n": {CPU: cpu, Memory: mem}}
	return w
}

func TestGrowthIsUnlimitedByDefault(t *testing.T) {
	w := workload(1, HPA{}, hotCPU(500, 1000, 16000))
	wantAll(t, atOnce(uncapped(), w), 1, CPU, Size{20000, 40000})
	m := workload(1, HPA{}, hotMemory(256*mi, 256*mi, 40960*mi))
	wantAll(t, atOnce(uncapped(), m), 1, Memory, Size{51200 * mi, 51200 * mi})
}

func TestNodeRoomLimitsGrowth(t *testing.T) {
	res := atOnce(uncapped(), onNode(workload(1, HPA{}, hotCPU(500, 0, 800)), 200, 0))
	wantAll(t, res, 1, CPU, Size{Request: 700})
	if !hasNote(res, NoteNodeFull) {
		t.Fatalf("want NodeFull, got %+v", res.Notes)
	}
}

func TestPodsOnOneNodeShareItsRoom(t *testing.T) {
	w := onNode(workload(3, HPA{}, hotCPU(500, 0, 800)), 700, 0)
	var given int64
	for _, c := range atOnce(uncapped(), w).Changes {
		given += c.To.Request - c.From.Request
	}
	if given != 700 {
		t.Fatalf("want exactly the 700m that are free, got %d", given)
	}
	if w.Free["n"][CPU] != 700 {
		t.Fatal("input modified")
	}
}

func TestOvercommittedNodeGivesNothing(t *testing.T) {
	wantNoChange(t, atOnce(uncapped(), onNode(workload(1, HPA{}, hotMemory(100*mi, 0, 95*mi)), 0, -50*mi)))
}

func TestFullNodeRaisesHPAMaxWithoutBound(t *testing.T) {
	h := atMax(40)
	res := run(uncapped(), onNode(workload(40, h, hotCPU(500, 0, 800)), 0, 0), 30*time.Second)
	if res.HPA != HPARaise {
		t.Fatalf("want Raise, got %+v", res)
	}
}

func TestCrumbsOnAFullNodeCountAsNone(t *testing.T) {
	w := onNode(workload(4, atMax(4), hotCPU(500, 0, 800)), 20, 0)
	res := run(uncapped(), w, 30*time.Second)
	wantNoChange(t, res)
	if res.HPA != HPARaise || !hasNote(res, NoteNodeFull) {
		t.Fatalf("got %+v", res)
	}
}
