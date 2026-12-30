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

package v1

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalev1 "example.io/auto-resize-controller/api/v1"
)

const (
	namespace = "shop"
	manifest  = "48Mi/64Mi"
)

type fakeReader struct {
	client.Reader
	policy autoscalev1.ClusterAutoResize
	err    error
}

func (f fakeReader) Get(_ context.Context, _ client.ObjectKey, out client.Object, _ ...client.GetOption) error {
	if f.err == nil {
		f.policy.DeepCopyInto(out.(*autoscalev1.ClusterAutoResize))
	}
	return f.err
}

func policy(change func(*autoscalev1.ClusterAutoResize)) autoscalev1.ClusterAutoResize {
	p := autoscalev1.ClusterAutoResize{Status: autoscalev1.ClusterAutoResizeStatus{Learned: []autoscalev1.LearnedSize{{
		Namespace: namespace, ReplicaSet: "web-1", UID: "rs", Container: "app",
		MemoryRequest: resource.MustParse("72Mi"), MemoryLimit: resource.MustParse("96Mi"), Attempts: 1,
	}}}}
	if change != nil {
		change(&p)
	}
	return p
}

func pod(owner types.UID, memory string) *corev1.Pod {
	controller := true
	quantities := func(m string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse(m)}
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, OwnerReferences: []metav1.OwnerReference{{
			Kind: "ReplicaSet", Name: "web-1", UID: owner, Controller: &controller,
		}}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "app", Resources: corev1.ResourceRequirements{Requests: quantities("48Mi"), Limits: quantities(memory)}},
			{Name: "side", Resources: corev1.ResourceRequirements{Requests: quantities("16Mi"), Limits: quantities("16Mi")}},
		}},
	}
}

func TestDefault(t *testing.T) {
	for name, tc := range map[string]struct {
		reader fakeReader
		pod    *corev1.Pod
		want   string
	}{
		"learned size is applied":        {fakeReader{policy: policy(nil)}, pod("rs", "64Mi"), "72Mi/96Mi"},
		"other ReplicaSets are not":      {fakeReader{policy: policy(nil)}, pod("other", "64Mi"), manifest},
		"memory is never lowered":        {fakeReader{policy: policy(nil)}, pod("rs", "128Mi"), "48Mi/128Mi"},
		"an unreadable policy is no bar": {fakeReader{err: errors.New("down")}, pod("rs", "64Mi"), manifest},
		"exhausted sizes are not applied": {fakeReader{policy: policy(func(p *autoscalev1.ClusterAutoResize) {
			p.Status.Learned[0].Exhausted = true
		})}, pod("rs", "64Mi"), manifest},
		"DryRun changes nothing": {fakeReader{policy: policy(func(p *autoscalev1.ClusterAutoResize) {
			p.Spec.Mode = autoscalev1.ModeDryRun
		})}, pod("rs", "64Mi"), manifest},
		"excluded namespaces are left alone": {fakeReader{policy: policy(func(p *autoscalev1.ClusterAutoResize) {
			p.Spec.ExcludeNamespaces = []string{namespace}
		})}, pod("rs", "64Mi"), manifest},
	} {
		if err := (&PodDefaulter{Reader: tc.reader}).Default(context.Background(), tc.pod); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		r := tc.pod.Spec.Containers[0].Resources
		if got := r.Requests.Memory().String() + "/" + r.Limits.Memory().String(); got != tc.want {
			t.Errorf("%s: want %s, got %s", name, tc.want, got)
		}
		if got := tc.pod.Spec.Containers[1].Resources.Limits.Memory().String(); got != "16Mi" {
			t.Errorf("%s: the other container was changed to %s", name, got)
		}
	}
}
