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
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalev1 "example.io/auto-resize-controller/api/v1"
	"example.io/auto-resize-controller/internal/decision"
)

const (
	containerName  = "app"
	deploymentName = "web"
	sidecarName    = "side"
	podName        = "web-1-0" // The first pod of createWorkload.
)

// fakeMetrics stands in for metrics-server, which envtest does not run.
type fakeMetrics struct {
	client.Reader
	now   *time.Time
	ns    string
	usage map[string]corev1.ResourceList // by pod
	err   error
}

func (f *fakeMetrics) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	if f.err != nil {
		return f.err
	}
	out := list.(*metricsv1beta1.PodMetricsList)
	for pod, usage := range f.usage {
		out.Items = append(out.Items, metricsv1beta1.PodMetrics{
			ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: pod},
			Timestamp:  metav1.NewTime(*f.now),
			Containers: []metricsv1beta1.ContainerMetrics{{Name: containerName, Usage: usage}},
		})
	}
	return nil
}

func resources(cpu, memory string) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse(cpu),
		corev1.ResourceMemory: resource.MustParse(memory),
	}
}

// policyName is the only name the CRD allows.
const policyName = "default"

var _ = Describe("ClusterAutoResize controller", func() {
	var (
		ns         string
		now        time.Time
		metrics    *fakeMetrics
		reconciler *ClusterAutoResizeReconciler
		rs         *appsv1.ReplicaSet

		maxGrowthFactor *int32
		nodeName        string
	)

	// The API server is shared by all specs, so each one gets its own namespace.
	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		maxGrowthFactor, nodeName = nil, ""
		now = time.Now()
		metrics = &fakeMetrics{now: &now, ns: ns, usage: map[string]corev1.ResourceList{}}
		reconciler = &ClusterAutoResizeReconciler{
			Client: k8sClient, MetricsReader: metrics, Now: func() time.Time { return now },
		}
	})

	createPolicy := func(mode autoscalev1.Mode) {
		policy := &autoscalev1.ClusterAutoResize{
			ObjectMeta: metav1.ObjectMeta{Name: policyName},
			Spec: autoscalev1.ClusterAutoResizeSpec{
				Mode:            mode,
				MaxGrowthFactor: maxGrowthFactor,
			},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, policy)).To(Succeed()) })
	}

	// createWorkload creates a ReplicaSet of the Deployment "web" with running pods.
	// envtest has no controllers and no kubelet, so both are played by hand.
	createWorkload := func(replicas int, annotations map[string]string, usage corev1.ResourceList) {
		labels := map[string]string{"name": deploymentName}
		spec := corev1.PodSpec{Containers: []corev1.Container{{
			Name: containerName, Image: containerName,
			Resources: corev1.ResourceRequirements{
				Requests: resources("500m", "256Mi"), Limits: resources("1", "512Mi"),
			},
		}}}
		isController := true
		rs = &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns, Name: "web-1", Annotations: annotations,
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
		for i := range replicas {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns, Name: fmt.Sprintf("web-1-%d", i), Labels: labels,
					OwnerReferences: []metav1.OwnerReference{
						*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet")),
					},
				},
				Spec: spec,
			}
			pod.Spec.NodeName = nodeName
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			pod.Status.Phase = corev1.PodRunning
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			metrics.usage[pod.Name] = usage
		}
	}

	createHPA := func(current int32) {
		target := int32(80)
		hpa := &autoscalingv2.HorizontalPodAutoscaler{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: deploymentName},
			Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
				ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: appsv1.SchemeGroupVersion.String(), Kind: deploymentKind, Name: deploymentName},
				MaxReplicas:    4,
				Metrics: []autoscalingv2.MetricSpec{{
					Type: autoscalingv2.ResourceMetricSourceType,
					Resource: &autoscalingv2.ResourceMetricSource{
						Name: corev1.ResourceCPU,
						Target: autoscalingv2.MetricTarget{
							Type: autoscalingv2.UtilizationMetricType, AverageUtilization: &target,
						},
					},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, hpa)).To(Succeed())
		hpa.Status.CurrentReplicas = current
		hpa.Status.DesiredReplicas = current
		Expect(k8sClient.Status().Update(ctx, hpa)).To(Succeed())
	}

	reconcileFor := func(d time.Duration) {
		for end := now.Add(d); ; now = now.Add(interval) {
			res, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: policyName}})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(interval))
			if !now.Before(end) {
				return
			}
		}
	}

	expectSize := func(requestCPU, limitCPU, requestMemory, limitMemory string) {
		GinkgoHelper()
		var pods corev1.PodList
		Expect(k8sClient.List(ctx, &pods, client.InNamespace(ns))).To(Succeed())
		Expect(pods.Items).NotTo(BeEmpty())
		for _, p := range pods.Items {
			got := p.Spec.Containers[0].Resources
			Expect([]string{
				got.Requests.Cpu().String(), got.Limits.Cpu().String(),
				got.Requests.Memory().String(), got.Limits.Memory().String(),
			}).To(Equal([]string{requestCPU, limitCPU, requestMemory, limitMemory}), p.Name)
		}
	}

	It("resizes CPU of running pods when the HPA is at max, and nothing else", func() {
		createPolicy(autoscalev1.ModeResize)
		createWorkload(4, nil, resources("800m", "100Mi"))
		createHPA(4)
		reconcileFor(0)
		expectSize("1", "2", "256Mi", "512Mi")

		var after appsv1.ReplicaSet
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rs), &after)).To(Succeed())
		Expect(after.ResourceVersion).To(Equal(rs.ResourceVersion))
	})

	It("leaves CPU to an HPA that can still scale", func() {
		createPolicy(autoscalev1.ModeResize)
		createWorkload(3, nil, resources("800m", "100Mi"))
		createHPA(3)
		reconcileFor(2 * time.Minute)
		expectSize("500m", "1", "256Mi", "512Mi")
	})

	It("resizes memory at once", func() {
		createPolicy(autoscalev1.ModeResize)
		createWorkload(2, nil, resources("100m", "240Mi"))
		createHPA(2)
		reconcileFor(0)
		expectSize("500m", "1", "320Mi", "640Mi")
	})

	It("changes nothing in DryRun", func() {
		createPolicy(autoscalev1.ModeDryRun)
		createWorkload(1, nil, resources("900m", "250Mi"))
		reconcileFor(2 * time.Minute)
		expectSize("500m", "1", "256Mi", "512Mi")
	})

	It("honours the opt-out annotation", func() {
		createPolicy(autoscalev1.ModeResize)
		createWorkload(1, map[string]string{EnabledAnnotation: "false"}, resources("900m", "250Mi"))
		reconcileFor(2 * time.Minute)
		expectSize("500m", "1", "256Mi", "512Mi")
	})

	It("restarts timers when metrics.k8s.io was unavailable", func() {
		createPolicy(autoscalev1.ModeResize)
		createWorkload(1, nil, resources("450m", "100Mi"))
		reconcileFor(0)
		metrics.err = fmt.Errorf("unavailable")
		now = now.Add(interval)
		reconcileFor(time.Minute)
		metrics.err = nil
		now = now.Add(interval)
		reconcileFor(0)
		expectSize("500m", "1", "256Mi", "512Mi")
	})

	It("acts by default", func() {
		createPolicy("")
		createWorkload(1, nil, resources("800m", "100Mi"))
		reconcileFor(0)
		expectSize("1", "2", "256Mi", "512Mi")
	})

	It("raises memory after an OOM kill without waiting for metrics", func() {
		createPolicy(autoscalev1.ModeDryRun)
		createWorkload(1, nil, nil)
		metrics.usage = nil
		var pod corev1.Pod
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: podName}, &pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: containerName, Image: containerName, ImageID: containerName, RestartCount: 1,
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Reason: oomKilled, ExitCode: 137, FinishedAt: metav1.NewTime(now.Add(-time.Second)),
			}},
		}}
		Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
		metrics.err = fmt.Errorf("metrics-server is down")
		reconcileFor(time.Minute)
		expectSize("500m", "1", "256Mi", "512Mi")

		By("answering the kill that DryRun only logged, and answering it once")
		var policy autoscalev1.ClusterAutoResize
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: policyName}, &policy)).To(Succeed())
		policy.Spec.Mode = autoscalev1.ModeResize
		Expect(k8sClient.Update(ctx, &policy)).To(Succeed())
		reconcileFor(time.Minute)
		expectSize("500m", "1", "384Mi", "768Mi")
	})

	It("does not claim in DryRun that raising memory did not help", func() {
		createPolicy(autoscalev1.ModeDryRun)
		createWorkload(1, nil, nil)
		for range 6 {
			var pod corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: podName}, &pod)).To(Succeed())
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name: containerName, Image: containerName, ImageID: containerName, RestartCount: 1,
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Reason: oomKilled, ExitCode: 137, StartedAt: metav1.NewTime(now), FinishedAt: metav1.NewTime(now),
				}},
			}}
			Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			reconcileFor(20 * time.Second)
			for _, t := range reconciler.workloads {
				for n := range t.notes {
					Expect(n.Code).NotTo(Equal(decision.NoteGrowthNoHelp))
				}
			}
		}
		expectSize("500m", "1", "256Mi", "512Mi")
	})

	It("grows past any fixed size, but not past the node", func() {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "small"}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, node)).To(Succeed()) })
		node.Status.Allocatable = resources("16", "8Gi") // 10% stay free for others.
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		createPolicy(autoscalev1.ModeResize)
		nodeName = "small"
		createWorkload(1, nil, resources("8", "100Mi"))
		reconcileFor(0)
		expectSize("10", "20", "256Mi", "512Mi")
		for name := range metrics.usage {
			metrics.usage[name] = resources("15", "100Mi")
		}
		now = now.Add(interval)
		reconcileFor(0)
		expectSize("14400m", "28800m", "256Mi", "512Mi")
	})

	// createNode adds a ready node that takes new replicas.
	createNode := func(name string, allocatable corev1.ResourceList) {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, node)).To(Succeed()) })
		// The API server taints new nodes until they are ready.
		node.Spec.Taints = nil
		Expect(k8sClient.Update(ctx, node)).To(Succeed())
		node.Status.Allocatable = allocatable
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
	}

	It("takes memory back when raising it does not stop the OOM kills", func() {
		createPolicy(autoscalev1.ModeResize)
		createWorkload(1, nil, nil)
		metrics.usage = nil
		kill := func() {
			GinkgoHelper()
			var pod corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: podName}, &pod)).To(Succeed())
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name: containerName, Image: containerName, ImageID: containerName,
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Reason: oomKilled, ExitCode: 137, StartedAt: metav1.NewTime(now), FinishedAt: metav1.NewTime(now),
				}},
			}}
			Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
			reconcileFor(0)
			now = now.Add(10 * time.Second)
		}
		kill()
		kill()
		kill()
		expectSize("500m", "1", "864Mi", "1728Mi")
		for range 5 {
			kill()
			expectSize("500m", "1", "256Mi", "512Mi")
		}
	})

	Describe("a container that is OOMKilled at startup", func() {
		// crashLoop plays a kubelet whose pod is killed again on every start and then waits.
		crashLoop := func(change func(*corev1.Pod)) {
			GinkgoHelper()
			for range 4 {
				var pod corev1.Pod
				Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: podName}, &pod)).To(Succeed())
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name: containerName, Image: containerName, ImageID: containerName,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
					LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						Reason: oomKilled, ExitCode: 137,
						StartedAt: metav1.NewTime(now.Add(-time.Second)), FinishedAt: metav1.NewTime(now),
					}},
				}}
				if change != nil {
					change(&pod)
				}
				Expect(k8sClient.Status().Update(ctx, &pod)).To(Succeed())
				reconcileFor(0)
				now = now.Add(10 * time.Second)
			}
		}
		podExists := func() bool {
			GinkgoHelper()
			var pod corev1.Pod
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: podName}, &pod)
			Expect(client.IgnoreNotFound(err)).To(Succeed())
			return err == nil && pod.DeletionTimestamp == nil
		}
		learned := func() []autoscalev1.LearnedSize {
			GinkgoHelper()
			var policy autoscalev1.ClusterAutoResize
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: policyName}, &policy)).To(Succeed())
			return policy.Status.Learned
		}

		BeforeEach(func() {
			reconciler.RecreatePods = true
			createPolicy(autoscalev1.ModeResize)
			createWorkload(1, nil, nil)
			metrics.usage = nil
		})

		It("is evicted after a larger size was learned", func() {
			createNode("roomy", resources("16", "32Gi"))
			crashLoop(nil)
			expectSize("500m", "1", "256Mi", "512Mi")
			reconcileFor(0)
			Expect(learned()).To(HaveLen(1))
			Expect(learned()[0].MemoryRequest.String() + "/" + learned()[0].MemoryLimit.String()).To(Equal("384Mi/768Mi"))
			Expect(podExists()).To(BeTrue())
			reconcileFor(0)
			Expect(podExists()).To(BeFalse())

			By("forgetting the size with the ReplicaSet")
			Expect(k8sClient.Delete(ctx, rs)).To(Succeed())
			reconcileFor(0)
			Expect(learned()).To(BeEmpty())
		})

		It("stays without the webhook, or when no node has room", func() {
			crashLoop(nil)
			reconcileFor(time.Minute)
			Expect(learned()).To(BeEmpty())
			createNode("roomy", resources("16", "32Gi"))
			reconciler.RecreatePods = false
			reconcileFor(time.Minute)
			Expect(learned()).To(BeEmpty())
			Expect(podExists()).To(BeTrue())
		})

		It("is never evicted while somebody may be connected", func() {
			createNode("roomy", resources("16", "32Gi"))
			for name, change := range map[string]func(*corev1.Pod){
				"another container runs": func(p *corev1.Pod) {
					p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{
						Name: sidecarName, Image: sidecarName, ImageID: sidecarName,
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now)}},
					})
				},
				"the container itself runs": func(p *corev1.Pod) {
					p.Status.ContainerStatuses[0].State = corev1.ContainerState{
						Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now)},
					}
				},
				"the pod is ready": func(p *corev1.Pod) { p.Status.Conditions[0].Status = corev1.ConditionTrue },
			} {
				By(name)
				crashLoop(change)
				reconcileFor(2 * time.Minute)
				Expect(podExists()).To(BeTrue())
				Expect(learned()).To(BeEmpty())
			}
		})

		It("stays when the pod changed after it was judged", func() {
			var seen corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: podName}, &seen)).To(Succeed())
			started := seen.DeepCopy()
			started.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name: containerName, Image: containerName, ImageID: containerName,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now)}},
			}}
			Expect(k8sClient.Status().Update(ctx, started)).To(Succeed())
			reconciler.evict(ctx, &tracked{}, &seen, autoscalev1.LearnedSize{}, now)
			Expect(podExists()).To(BeTrue())
		})

		It("gives up when no size helps, and frees the memory", func() {
			createNode("roomy", resources("16", "32Gi"))
			policy := &autoscalev1.ClusterAutoResize{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: policyName}, policy)).To(Succeed())
			policy.Status.Learned = []autoscalev1.LearnedSize{{
				Namespace: ns, ReplicaSet: rs.Name, UID: rs.UID, Container: containerName, Attempts: maxAttempts,
				MemoryRequest: resource.MustParse("256Mi"), MemoryLimit: resource.MustParse("512Mi"),
			}}
			Expect(k8sClient.Status().Update(ctx, policy)).To(Succeed())
			crashLoop(nil)
			reconcileFor(2 * time.Minute)
			Expect(learned()[0].Exhausted).To(BeTrue())
			Expect(podExists()).To(BeTrue())
			expectSize("500m", "1", "256Mi", "512Mi")
		})
	})

	It("does not raise maxReplicas into the reserve of the nodes", func() {
		factor := int32(4)
		maxGrowthFactor = &factor
		createPolicy(autoscalev1.ModeResize)
		createNode("tight", resources("550m", "8Gi")) // A 500m replica fits, but only into the reserve.
		createWorkload(4, nil, resources("5", "100Mi"))
		createHPA(4)
		reconcileFor(2 * time.Minute)
		var h autoscalingv2.HorizontalPodAutoscaler
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, &h)).To(Succeed())
		Expect(h.Spec.MaxReplicas).To(BeEquivalentTo(4))
	})

	It("raises and restores maxReplicas of the HPA", func() {
		createNode("roomy", resources("16", "32Gi"))
		factor := int32(4)
		maxGrowthFactor = &factor
		createPolicy(autoscalev1.ModeResize)
		createWorkload(4, nil, resources("5", "100Mi")) // Far beyond the 4x cap of 2 CPUs.
		createHPA(4)
		hpa := func() *autoscalingv2.HorizontalPodAutoscaler {
			var h autoscalingv2.HorizontalPodAutoscaler
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, &h)).To(Succeed())
			return &h
		}
		reconcileFor(20 * time.Second)
		expectSize("2", "4", "256Mi", "512Mi")
		Expect(hpa().Spec.MaxReplicas).To(BeEquivalentTo(4))
		reconcileFor(20 * time.Second)
		Expect(hpa().Spec.MaxReplicas).To(BeEquivalentTo(5))
		Expect(hpa().Annotations).To(HaveKeyWithValue(originalMaxAnnotation, "4"))

		for name := range metrics.usage {
			metrics.usage[name] = resources("1", "100Mi")
		}
		reconcileFor(31 * time.Minute)
		Expect(hpa().Spec.MaxReplicas).To(BeEquivalentTo(4))
		Expect(hpa().Annotations).NotTo(HaveKey(originalMaxAnnotation))
	})

	It("leaves system-critical workloads and unlisted namespaces alone", func() {
		all := namespaceFilter(autoscalev1.ClusterAutoResizeSpec{})
		Expect(all("shop")).To(BeTrue())
		Expect([]bool{all("kube-system"), all("kube-public"), all("kube-node-lease")}).To(HaveEach(false))
		some := namespaceFilter(autoscalev1.ClusterAutoResizeSpec{IncludeNamespaces: []string{"shop", "kube-system"}})
		Expect([]bool{some("shop"), some("other"), some("kube-system")}).To(Equal([]bool{true, false, false}))
		calico := &appsv1.ReplicaSet{}
		calico.Spec.Template.Spec.PriorityClassName = "system-cluster-critical"
		Expect(systemCritical(calico)).To(BeTrue())
	})

	It("accepts only a policy named default", func() {
		policy := &autoscalev1.ClusterAutoResize{
			ObjectMeta: metav1.ObjectMeta{Name: "other"},
		}
		Expect(k8sClient.Create(ctx, policy)).To(MatchError(ContainSubstring("named default")))
	})

	It("never touches kube-system", func() {
		createPolicy(autoscalev1.ModeResize)
		ns, metrics.ns = metav1.NamespaceSystem, metav1.NamespaceSystem
		createWorkload(1, nil, resources("900m", "250Mi"))
		reconcileFor(time.Minute)
		expectSize("500m", "1", "256Mi", "512Mi")
	})
})

var _ = metricsv1beta1.AddToScheme(scheme.Scheme)
