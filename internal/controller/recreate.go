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

package controller

import (
	"context"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	autoscalev1 "example.io/auto-resize-controller/api/v1"
	"example.io/auto-resize-controller/internal/decision"
)

const (
	// maxAttempts is how many sizes are tried for new pods, each half as large again:
	// up to five times the manifest.
	maxAttempts = 4
	// evictionPause gives a new pod time to prove itself before another one is replaced.
	evictionPause = time.Minute
)

// recreate replaces a pod that is OOMKilled at startup and cannot be helped in place. It
// first records a larger size in the policy's status, for the pod webhook. The next
// evaluation reads it back, sees that the pod is smaller than that, and evicts it.
func (r *ClusterAutoResizeReconciler) recreate(
	ctx context.Context, policy *autoscalev1.ClusterAutoResize, t *tracked, rs *appsv1.ReplicaSet,
	pods []*corev1.Pod, c decision.Recreation, hasRoom func(*corev1.PodTemplateSpec) bool, now time.Time,
) {
	log := logf.FromContext(ctx).WithValues("pod", c.Pod, "container", c.Container)
	if now.Sub(t.evictedAt) < evictionPause || !settled(rs, pods) {
		return // One pod at a time.
	}
	i := slices.IndexFunc(policy.Status.Learned, func(l autoscalev1.LearnedSize) bool {
		return l.UID == rs.UID && l.Container == c.Container
	})
	entry := autoscalev1.LearnedSize{Namespace: rs.Namespace, ReplicaSet: rs.Name, UID: rs.UID, Container: c.Container}
	if i >= 0 {
		entry = policy.Status.Learned[i]
	}
	if entry.Exhausted {
		return
	}
	if i >= 0 && c.Failed.Limit < entry.MemoryLimit.Value() {
		if hasRoom(withMemory(&rs.Spec.Template, entry)) {
			r.evict(ctx, t, podNamed(pods, c.Pod), entry, now)
		}
		return
	}

	// Nothing was learned yet, or the pod already had the learned size.
	if entry.Attempts >= maxAttempts || c.To.Limit == 0 {
		if i < 0 {
			return // A cap forbids any larger size.
		}
		entry.Exhausted = true
	} else {
		entry.Attempts++
		entry.MemoryRequest = *resource.NewQuantity(c.To.Request, resource.BinarySI)
		entry.MemoryLimit = *resource.NewQuantity(c.To.Limit, resource.BinarySI)
		if !hasRoom(withMemory(&rs.Spec.Template, entry)) {
			return
		}
	}
	learned := slices.Clone(policy.Status.Learned)
	if i >= 0 {
		learned[i] = entry
	} else {
		learned = append(learned, entry)
	}
	if err := r.saveLearned(ctx, policy, learned); err != nil {
		log.Error(err, "Could not save the learned size")
		return
	}
	if !entry.Exhausted {
		log.Info("Learned a larger size for new Pods", "attempt", entry.Attempts,
			"memoryRequest", entry.MemoryRequest.String(), "memoryLimit", entry.MemoryLimit.String())
		return
	}
	log.Info("No larger size helped, new Pods start with the manifest's size again", "attempts", entry.Attempts)
	// Memory that did not help must not stay reserved.
	pod := podNamed(pods, c.Pod)
	r.resize(ctx, map[string]*corev1.Pod{pod.Name: pod}, []decision.Change{{
		Pod: c.Pod, Container: c.Container, Resource: decision.Memory,
		From: c.Failed, To: c.Manifest, Usage: c.Failed.Limit, Reverted: true,
	}})
}

// evict removes exactly the pod that was judged. If anything about it has changed since,
// for example because a container was started, the API server refuses. PodDisruptionBudgets
// are respected.
func (r *ClusterAutoResizeReconciler) evict(
	ctx context.Context, t *tracked, pod *corev1.Pod, size autoscalev1.LearnedSize, now time.Time,
) {
	log := logf.FromContext(ctx).WithValues("pod", pod.Name, "container", size.Container,
		"memoryRequest", size.MemoryRequest.String(), "memoryLimit", size.MemoryLimit.String())
	t.evictedAt = now // After a refusal too: the next try can wait.
	err := r.SubResource("eviction").Create(ctx, pod.DeepCopy(), &policyv1.Eviction{
		DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{
			UID: &pod.UID, ResourceVersion: &pod.ResourceVersion,
		}},
	})
	if apierrors.IsTooManyRequests(err) || apierrors.IsConflict(err) {
		// A PodDisruptionBudget protects the pod, or it has changed: nothing is wrong.
		log.Info("Eviction refused, the Pod stays", "reason", err.Error())
		return
	}
	if err != nil {
		log.Error(err, "Could not evict Pod")
		return
	}
	log.Info("Evicted a Pod that cannot start, the new one gets the learned size")
}

// saveLearned names the resourceVersion, so that nothing learned in between is lost.
func (r *ClusterAutoResizeReconciler) saveLearned(
	ctx context.Context, policy *autoscalev1.ClusterAutoResize, learned []autoscalev1.LearnedSize,
) error {
	old := policy.DeepCopy()
	policy.Status.Learned = learned
	err := r.Status().Patch(ctx, policy, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{}))
	if err != nil {
		old.DeepCopyInto(policy)
	}
	return err
}

// forgetLearned drops the sizes of ReplicaSets that no longer exist.
func (r *ClusterAutoResizeReconciler) forgetLearned(
	ctx context.Context, policy *autoscalev1.ClusterAutoResize, replicaSets []appsv1.ReplicaSet,
) {
	if len(policy.Status.Learned) == 0 {
		return
	}
	exists := map[types.UID]bool{}
	for i := range replicaSets {
		exists[replicaSets[i].UID] = true
	}
	kept := slices.DeleteFunc(slices.Clone(policy.Status.Learned), func(l autoscalev1.LearnedSize) bool { return !exists[l.UID] })
	if len(kept) == len(policy.Status.Learned) {
		return
	}
	if err := r.saveLearned(ctx, policy, kept); err != nil {
		logf.FromContext(ctx).Error(err, "Could not drop outdated learned sizes")
	}
}

// settled reports whether the ReplicaSet has all its pods, each on a node and none
// leaving. Only then may another one be replaced.
func settled(rs *appsv1.ReplicaSet, pods []*corev1.Pod) bool {
	var present int32
	for _, p := range pods {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodPending {
			return false
		}
		present++
	}
	return rs.Spec.Replicas == nil || present >= *rs.Spec.Replicas
}

func podNamed(pods []*corev1.Pod, name string) *corev1.Pod {
	for _, p := range pods {
		if p.Name == name {
			return p
		}
	}
	return nil
}

func learnedRequests(policy *autoscalev1.ClusterAutoResize, uid types.UID) map[string]int64 {
	out := map[string]int64{}
	for _, l := range policy.Status.Learned {
		if l.UID == uid && !l.Exhausted {
			out[l.Container] = l.MemoryRequest.Value()
		}
	}
	return out
}

func withMemory(template *corev1.PodTemplateSpec, size autoscalev1.LearnedSize) *corev1.PodTemplateSpec {
	out := template.DeepCopy()
	raiseMemory(&out.Spec, size)
	return out
}

// raiseMemory gives the container the learned size and reports whether that changed
// anything. It never lowers memory and never adds a request or limit the pod did not have.
func raiseMemory(spec *corev1.PodSpec, size autoscalev1.LearnedSize) bool {
	for _, list := range [][]corev1.Container{spec.Containers, spec.InitContainers} {
		for i := range list {
			c := &list[i]
			limit, ok := c.Resources.Limits[corev1.ResourceMemory]
			if c.Name != size.Container || !ok || limit.Cmp(size.MemoryLimit) >= 0 {
				continue
			}
			c.Resources.Limits[corev1.ResourceMemory] = size.MemoryLimit
			if request, ok := c.Resources.Requests[corev1.ResourceMemory]; ok && request.Cmp(size.MemoryRequest) < 0 {
				c.Resources.Requests[corev1.ResourceMemory] = size.MemoryRequest
			}
			return true
		}
	}
	return false
}

// ApplyLearned gives a new pod the sizes learned for its ReplicaSet, and returns them.
func ApplyLearned(policy *autoscalev1.ClusterAutoResize, namespace string, pod *corev1.Pod) []autoscalev1.LearnedSize {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || policy.Spec.Mode == autoscalev1.ModeDryRun || !namespaceFilter(policy.Spec)(namespace) {
		return nil
	}
	var applied []autoscalev1.LearnedSize
	for _, l := range policy.Status.Learned {
		if l.UID == owner.UID && l.Namespace == namespace && !l.Exhausted && raiseMemory(&pod.Spec, l) {
			applied = append(applied, l)
		}
	}
	return applied
}
