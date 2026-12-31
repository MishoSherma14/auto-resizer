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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalev1 "example.io/auto-resize-controller/api/v1"
)

type brokenReader struct{ client.Reader }

func (brokenReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return fmt.Errorf("no such kind")
}

var _ = Describe("Workload profiles", func() {
	var (
		ns         string
		now        time.Time
		metrics    *fakeMetrics
		reconciler *ClusterAutoResizeReconciler
		policy     *autoscalev1.ClusterAutoResize
	)

	newReconciler := func() *ClusterAutoResizeReconciler {
		return &ClusterAutoResizeReconciler{
			Client: k8sClient, MetricsReader: metrics, ProfileReader: k8sClient, Now: func() time.Time { return now },
		}
	}

	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		now = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
		metrics = &fakeMetrics{now: &now, ns: ns, usage: map[string]corev1.ResourceList{}}
		reconciler = newReconciler()
		policy = &autoscalev1.ClusterAutoResize{
			ObjectMeta: metav1.ObjectMeta{Name: policyName},
			Spec:       autoscalev1.ClusterAutoResizeSpec{Mode: autoscalev1.ModeDryRun, IncludeNamespaces: []string{ns}},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, policy)).To(Succeed()) })
	})

	// rollout creates one ReplicaSet of the Deployment with one running pod.
	rollout := func(revision, cpu string, usage corev1.ResourceList) *appsv1.ReplicaSet {
		GinkgoHelper()
		labels := map[string]string{"revision": revision}
		spec := corev1.PodSpec{Containers: []corev1.Container{{
			Name: containerName, Image: containerName,
			Resources: corev1.ResourceRequirements{Requests: resources(cpu, "256Mi"), Limits: resources("4", "512Mi")},
		}}}
		isController := true
		rs := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns, Name: "web-" + revision, Annotations: map[string]string{revisionAnnotation: revision},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: appsv1.SchemeGroupVersion.String(), Kind: deploymentKind, Name: deploymentName, UID: "d", Controller: &isController,
				}},
			},
			Spec: appsv1.ReplicaSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: spec},
			},
		}
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: rs.Name + "-0", Labels: labels, OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet")),
			}},
			Spec: spec,
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		metrics.usage[pod.Name] = usage
		return rs
	}

	run := func(d time.Duration) {
		GinkgoHelper()
		for end := now.Add(d); now.Before(end); now = now.Add(15 * time.Second) {
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: policyName}})
			Expect(err).NotTo(HaveOccurred())
		}
	}

	saved := func() *autoscalev1.WorkloadProfile {
		GinkgoHelper()
		p := &autoscalev1.WorkloadProfile{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: deploymentName}, p)).To(Succeed())
		return p
	}

	It("keeps the history over a rollout and a controller restart", func() {
		old := rollout("1", "500m", resources("900m", "100Mi"))
		run(12 * time.Minute)
		p := saved()
		Expect(p.OwnerReferences).To(HaveLen(1))
		Expect(p.OwnerReferences[0].UID).To(Equal(types.UID("d")))
		Expect(p.Status.Verdict).To(Equal(autoscalev1.VerdictRisk))
		Expect(p.Status.CPU.Request.String()).To(Equal("500m"))
		Expect(p.Status.CPU.Peak.String()).To(Equal("900m"))
		Expect(p.Status.CPU.Suggested.String()).To(Equal("1350m"))

		By("restarting the controller after a new rollout, which uses little")
		Expect(k8sClient.Delete(ctx, old)).To(Succeed())
		delete(metrics.usage, "web-1-0")
		rollout("2", "2", resources("50m", "100Mi"))
		reconciler = newReconciler()
		run(12 * time.Minute)
		p = saved()
		Expect(p.Status.CPU.Request.String()).To(Equal("2"))
		Expect(p.Status.CPU.Peak.String()).To(Equal("900m"))
		// The message of the old verdict is gone, so the status was replaced, not merged.
		Expect(p.Status.Verdict).To(Equal(autoscalev1.VerdictLearning))
		Expect(p.Status.Containers[0].CPU.Message).To(BeEmpty())
	})

	It("shows a corrected manifest soon", func() {
		rollout("1", "500m", resources("900m", "100Mi"))
		run(12 * time.Minute)
		rollout("2", "1500m", resources("900m", "100Mi"))
		run(75 * time.Second)
		Expect(saved().Status.CPU.Request.String()).To(Equal("1500m"))
		Expect(saved().Status.Verdict).To(Equal(autoscalev1.VerdictLearning))
	})

	It("does not write when nothing has changed", func() {
		rollout("1", "500m", resources("100m", "100Mi"))
		run(12 * time.Minute)
		before := saved().ResourceVersion
		run(12 * time.Minute)
		Expect(saved().ResourceVersion).To(Equal(before))
	})

	It("creates a deleted profile again, with its history", func() {
		rollout("1", "500m", resources("900m", "100Mi"))
		run(12 * time.Minute)
		Expect(k8sClient.Delete(ctx, saved())).To(Succeed())
		metrics.usage["web-1-0"] = resources("950m", "100Mi")
		run(24 * time.Minute)
		Expect(saved().Status.CPU.Peak.String()).To(Equal("950m"))
	})

	It("takes over the profile of an earlier Deployment with the same name", func() {
		old := &autoscalev1.WorkloadProfile{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: deploymentName,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: appsv1.SchemeGroupVersion.String(), Kind: deploymentKind, Name: deploymentName, UID: "old"}}}}
		Expect(k8sClient.Create(ctx, old)).To(Succeed())
		rollout("1", "500m", resources("100m", "100Mi"))
		run(time.Minute)
		Expect(saved().OwnerReferences).To(HaveLen(1))
		Expect(saved().OwnerReferences[0].UID).To(Equal(types.UID("d")))
	})

	It("goes on resizing when profiles cannot be read", func() {
		reconciler.ProfileReader = brokenReader{}
		policy.Spec.Mode = autoscalev1.ModeResize
		Expect(k8sClient.Update(ctx, policy)).To(Succeed())
		rs := rollout("1", "500m", resources("900m", "100Mi"))
		run(time.Minute)
		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: rs.Name + "-0"}, &pod)).To(Succeed())
		Expect(pod.Spec.Containers[0].Resources.Requests.Cpu().MilliValue()).To(BeNumerically(">", 1000))
	})

	It("can be turned off", func() {
		off := int32(0)
		policy.Spec.ProfileDays = &off
		Expect(k8sClient.Update(ctx, policy)).To(Succeed())
		rollout("1", "500m", resources("900m", "100Mi"))
		run(2 * time.Minute)
		var list autoscalev1.WorkloadProfileList
		Expect(k8sClient.List(ctx, &list, client.InNamespace(ns))).To(Succeed())
		Expect(list.Items).To(BeEmpty())
	})
})
