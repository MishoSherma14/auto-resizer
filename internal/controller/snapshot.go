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
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	resourcehelper "k8s.io/component-helpers/resource"
	schedulinghelper "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"

	autoscalev1 "example.io/auto-resize-controller/api/v1"
	"example.io/auto-resize-controller/internal/decision"
)

const (
	// EnabledAnnotation set to "false" on a Deployment, ReplicaSet or pod template
	// switches resizing off for that workload.
	EnabledAnnotation = "autoscale.example.io/enabled"

	// maxSampleAge tolerates metrics-server's default 60s resolution plus delay.
	maxSampleAge = 2 * time.Minute

	// These annotations on an HPA record a raised maxReplicas: its value before, and the
	// value the controller set.
	originalMaxAnnotation = "autoscale.example.io/original-max-replicas"
	raisedMaxAnnotation   = "autoscale.example.io/raised-max-replicas"

	// startupGrace is how long a pod that is not ready is presumed to be starting.
	startupGrace = 5 * time.Minute

	// startupKill is how soon after its start a container must die to count as killed at
	// startup.
	startupKill = 10 * time.Second

	// defaultNodeReserve applies when the policy does not set nodeReservePercent.
	defaultNodeReserve = 10

	// oomKilled is the reason the kubelet gives for such a termination.
	oomKilled = "OOMKilled"
)

// policyConfig validates what the CRD schema cannot express.
func policyConfig(spec autoscalev1.ClusterAutoResizeSpec) (decision.Config, error) {
	cfg := decision.Config{
		TargetUtilization: int64(spec.TargetUtilization),
		ScaleUpAfter:      30 * time.Second,
		ScaleDownAfter:    30 * time.Minute,
		MaxPerPod:         map[decision.Resource]int64{},
		MaxSampleAge:      maxSampleAge,

		NodeReservePercent: defaultNodeReserve,
	}
	if spec.NodeReservePercent != nil {
		cfg.NodeReservePercent = int64(*spec.NodeReservePercent)
	}
	if m := spec.MaxPerPod; m != nil {
		if m.CPU != nil {
			cfg.MaxPerPod[decision.CPU] = m.CPU.MilliValue()
		}
		if m.Memory != nil {
			cfg.MaxPerPod[decision.Memory] = m.Memory.Value()
		}
		for r, v := range cfg.MaxPerPod {
			if v <= 0 {
				return cfg, fmt.Errorf("maxPerPod.%s must be positive", r)
			}
		}
	}
	if spec.MaxGrowthFactor != nil {
		cfg.MaxGrowthFactor = int64(*spec.MaxGrowthFactor)
	}
	if spec.MaxReplicasFactor != nil {
		cfg.MaxReplicasFactor = int64(*spec.MaxReplicasFactor)
	}
	if cfg.TargetUtilization == 0 {
		cfg.TargetUtilization = 80
	}
	if spec.ScaleUpAfter != nil {
		cfg.ScaleUpAfter = spec.ScaleUpAfter.Duration
	}
	if spec.ScaleDownAfter != nil {
		cfg.ScaleDownAfter = spec.ScaleDownAfter.Duration
	}
	if o := spec.Optimize; o != nil && o.Enabled {
		cfg.OptimizeWindow = 24 * time.Hour
		if o.Window != nil {
			cfg.OptimizeWindow = o.Window.Duration
		}
		cfg.OptimizeMinimum = map[decision.Resource]int64{
			decision.CPU:    max(o.Minimum.CPU.MilliValue(), 1),
			decision.Memory: max(o.Minimum.Memory.Value(), 1<<20),
		}
		if cfg.OptimizeWindow < time.Minute {
			return cfg, fmt.Errorf("optimize.window must be at least 1m")
		}
	}
	if cfg.ScaleUpAfter < 0 || cfg.ScaleDownAfter < 0 {
		return cfg, fmt.Errorf("scaleUpAfter and scaleDownAfter must not be negative")
	}
	return cfg, nil
}

// namespaceFilter reports which namespaces are managed.
func namespaceFilter(spec autoscalev1.ClusterAutoResizeSpec) func(string) bool {
	excluded := sets.New(spec.ExcludeNamespaces...).
		Insert(metav1.NamespaceSystem, metav1.NamespacePublic, corev1.NamespaceNodeLease)
	included := sets.New(spec.IncludeNamespaces...)
	return func(ns string) bool {
		return !excluded.Has(ns) && (included.Len() == 0 || included.Has(ns))
	}
}

// systemCritical recognizes cluster components outside kube-system, such as a CNI.
func systemCritical(rs *appsv1.ReplicaSet) bool {
	class := rs.Spec.Template.Spec.PriorityClassName
	return class == "system-cluster-critical" || class == "system-node-critical"
}

// optedOut reads the ReplicaSet because the Deployment controller copies Deployment
// annotations to it. An unreadable value counts as opted out.
func optedOut(rs *appsv1.ReplicaSet) bool {
	for _, annotations := range []map[string]string{rs.Annotations, rs.Spec.Template.Annotations} {
		if v, ok := annotations[EnabledAnnotation]; ok {
			if enabled, err := strconv.ParseBool(v); err != nil || !enabled {
				return true
			}
		}
	}
	return false
}

type targetKey struct{ namespace, kind, name string }

// scaler is an HPA with what the rules need to know about it.
type scaler struct {
	decision.HPA
	object *autoscalingv2.HorizontalPodAutoscaler
}

// indexHPAs indexes the HPAs by their target. An HPA without a CPU metric will not
// react to CPU load, so for the CPU rule it does not exist.
func indexHPAs(hpas []autoscalingv2.HorizontalPodAutoscaler) map[targetKey]scaler {
	out := map[targetKey]scaler{}
	for i := range hpas {
		h := &hpas[i]
		ref := h.Spec.ScaleTargetRef
		original, changed := originalMax(h)
		out[targetKey{h.Namespace, ref.Kind, ref.Name}] = scaler{object: h, HPA: decision.HPA{
			Exists:            scalesOnCPU(h),
			AtMax:             h.Status.CurrentReplicas >= h.Spec.MaxReplicas,
			TargetUtilization: utilizationTargets(h),
			CurrentReplicas:   int64(h.Status.CurrentReplicas),
			MaxReplicas:       int64(h.Spec.MaxReplicas),
			OriginalMax:       original,
			ChangedElsewhere:  changed,
		}}
	}
	return out
}

// originalMax returns maxReplicas from before the controller raised it, and whether
// someone else has changed it since.
func originalMax(h *autoscalingv2.HorizontalPodAutoscaler) (original int64, changed bool) {
	current := int64(h.Spec.MaxReplicas)
	original, err1 := strconv.ParseInt(h.Annotations[originalMaxAnnotation], 10, 32)
	raised, err2 := strconv.ParseInt(h.Annotations[raisedMaxAnnotation], 10, 32)
	if err1 != nil || err2 != nil || original < 1 {
		return current, false
	}
	return original, raised != current
}

// hpaPatch names the resourceVersion, so a concurrent change by someone else wins.
func hpaPatch(s scaler, action decision.HPAAction) ([]byte, int64, error) {
	annotations := map[string]any{originalMaxAnnotation: nil, raisedMaxAnnotation: nil}
	target := s.MaxReplicas
	switch action {
	case decision.HPARaise:
		target++
		annotations[originalMaxAnnotation] = strconv.FormatInt(s.OriginalMax, 10)
		annotations[raisedMaxAnnotation] = strconv.FormatInt(target, 10)
	case decision.HPARestore:
		target = s.OriginalMax
	}
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"resourceVersion": s.object.ResourceVersion, "annotations": annotations},
		"spec":     map[string]any{"maxReplicas": target},
	})
	return patch, target, err
}

// utilizationTargets returns the lowest target per resource. Only utilization targets
// depend on the request, and so on what the controller does.
func utilizationTargets(h *autoscalingv2.HorizontalPodAutoscaler) map[decision.Resource]int64 {
	out := map[decision.Resource]int64{}
	add := func(name corev1.ResourceName, target autoscalingv2.MetricTarget) {
		if target.AverageUtilization == nil {
			return
		}
		r, t := decision.Resource(name), int64(*target.AverageUtilization)
		if old, ok := out[r]; !ok || t < old {
			out[r] = t
		}
	}
	for _, m := range h.Spec.Metrics {
		if m.Resource != nil {
			add(m.Resource.Name, m.Resource.Target)
		}
		if m.ContainerResource != nil {
			add(m.ContainerResource.Name, m.ContainerResource.Target)
		}
	}
	return out
}

func scalesOnCPU(h *autoscalingv2.HorizontalPodAutoscaler) bool {
	for _, m := range h.Spec.Metrics {
		if m.Resource != nil && m.Resource.Name == corev1.ResourceCPU ||
			m.ContainerResource != nil && m.ContainerResource.Name == corev1.ResourceCPU {
			return true
		}
	}
	return false
}

// hpaFor finds the HPA of the ReplicaSet's owner, or of a standalone ReplicaSet itself.
func hpaFor(rs *appsv1.ReplicaSet, hpas map[targetKey]scaler) scaler {
	if owner := metav1.GetControllerOf(rs); owner != nil {
		return hpas[targetKey{rs.Namespace, owner.Kind, owner.Name}]
	}
	return hpas[targetKey{rs.Namespace, "ReplicaSet", rs.Name}]
}

func resizable(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil &&
		pod.Spec.Resources == nil // Pod-level resources follow different resize rules.
}

func allocatableByNode(nodes []corev1.Node) map[string]map[decision.Resource]int64 {
	out := make(map[string]map[decision.Resource]int64, len(nodes))
	for i := range nodes {
		out[nodes[i].Name] = amounts(nodes[i].Status.Allocatable)
	}
	return out
}

// roomForReplica reports whether some node that may run the pod can take one more
// without using its reserve. A replica that only fits into the reserve would leave no
// room for the pods of others.
func roomForReplica(
	template *corev1.PodTemplateSpec, nodes []corev1.Node, free map[string]map[decision.Resource]int64, reservePercent int64,
) bool {
	if reservePercent <= 0 {
		return true
	}
	pod := &corev1.Pod{ObjectMeta: template.ObjectMeta, Spec: template.Spec}
	need := amounts(resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{}))
	affinity := nodeaffinity.GetRequiredNodeAffinity(pod)
	for i := range nodes {
		n := &nodes[i]
		if n.Spec.Unschedulable || !nodeReady(n) {
			continue
		}
		if _, repelled := schedulinghelper.FindMatchingUntoleratedTaint(logr.Discard(), n.Spec.Taints, pod.Spec.Tolerations,
			func(t *corev1.Taint) bool { return t.Effect != corev1.TaintEffectPreferNoSchedule }, false); repelled {
			continue
		}
		if ok, err := affinity.Match(n); err != nil || !ok {
			continue
		}
		size, fits := amounts(n.Status.Allocatable), true
		for _, r := range []decision.Resource{decision.CPU, decision.Memory} {
			fits = fits && free[n.Name][r]-size[r]*reservePercent/100 >= need[r]
		}
		if fits {
			return true
		}
	}
	return false
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// freeByNode returns what each node could still give: allocatable minus the requests of
// every pod on it, the way the scheduler and the kubelet count them.
func freeByNode(nodes []corev1.Node, pods []corev1.Pod) map[string]map[decision.Resource]int64 {
	out := make(map[string]map[decision.Resource]int64, len(nodes))
	for i := range nodes {
		out[nodes[i].Name] = amounts(nodes[i].Status.Allocatable)
	}
	for i := range pods {
		p := &pods[i]
		free, ok := out[p.Spec.NodeName]
		if !ok || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		requests := resourcehelper.PodRequests(p, resourcehelper.PodResourcesOptions{UseStatusResources: true})
		for r, v := range amounts(requests) {
			free[r] -= v
		}
	}
	return out
}

// snapshotPod takes what the rules need to know about a pod. learned is the memory
// request that new pods of the ReplicaSet start with, by container.
func snapshotPod(
	rs *appsv1.ReplicaSet, pod *corev1.Pod, m *metricsv1beta1.PodMetrics, learned map[string]int64, now time.Time,
) decision.Pod {
	out := decision.Pod{
		Name:          pod.Name,
		Node:          pod.Spec.NodeName,
		Initializing:  initializing(pod, now),
		ResizePending: conditionTrue(pod, corev1.PodResizePending),
		Down:          down(pod),
		Guaranteed:    pod.Status.QOSClass == corev1.PodQOSGuaranteed,
	}
	usage := map[string]corev1.ResourceList{}
	if m != nil {
		out.SampleTime = m.Timestamp.Time
		for _, c := range m.Containers {
			usage[c.Name] = c.Usage
		}
	}
	oomKills, running := map[string]*corev1.ContainerStateTerminated{}, map[string]bool{}
	for _, list := range [][]corev1.ContainerStatus{pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses} {
		for _, s := range list {
			oomKills[s.Name], running[s.Name] = lastOOMKill(s), s.State.Running != nil
		}
	}
	base := map[string]corev1.ResourceRequirements{}
	for _, c := range longRunning(&rs.Spec.Template.Spec) {
		base[c.Name] = c.Resources
	}
	for _, c := range longRunning(&pod.Spec) {
		container := decision.Container{
			Name:            c.Name,
			Current:         sizes(c.Resources),
			Base:            sizes(base[c.Name]),
			Usage:           amounts(usage[c.Name]),
			RestartOnResize: restartOnResize(c),
			LearnedMemory:   learned[c.Name],
			Running:         running[c.Name],
		}
		if kill := oomKills[c.Name]; kill != nil {
			container.OOMKilledAt, container.OOMStartedAt = kill.FinishedAt.Time, kill.StartedAt.Time
			container.KilledAtStartup = !kill.StartedAt.IsZero() && kill.FinishedAt.Sub(kill.StartedAt.Time) <= startupKill
		}
		out.Containers = append(out.Containers, container)
	}
	return out
}

func lastOOMKill(s corev1.ContainerStatus) *corev1.ContainerStateTerminated {
	var last *corev1.ContainerStateTerminated
	for _, t := range []*corev1.ContainerStateTerminated{s.State.Terminated, s.LastTerminationState.Terminated} {
		if t != nil && t.Reason == oomKilled && (last == nil || t.FinishedAt.After(last.FinishedAt.Time)) {
			last = t
		}
	}
	return last
}

// down reports whether nobody can be connected to the pod: it is not ready, none of its
// containers is running, sidecars and debug containers included, and one waits out a
// crash-loop back-off, so it is not about to start either.
func down(pod *corev1.Pod) bool {
	if conditionTrue(pod, corev1.PodReady) || len(pod.Status.ContainerStatuses) == 0 {
		return false
	}
	backingOff := false
	for _, list := range [][]corev1.ContainerStatus{
		pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses, pod.Status.EphemeralContainerStatuses,
	} {
		for _, s := range list {
			if s.State.Running != nil {
				return false
			}
			backingOff = backingOff || s.State.Waiting != nil && s.State.Waiting.Reason == "CrashLoopBackOff"
		}
	}
	return backingOff
}

// longRunning returns the containers plus the sidecars, which are init containers
// that keep running.
func longRunning(spec *corev1.PodSpec) []corev1.Container {
	out := append([]corev1.Container(nil), spec.Containers...)
	for _, c := range spec.InitContainers {
		if isSidecar(c) {
			out = append(out, c)
		}
	}
	return out
}

func isSidecar(c corev1.Container) bool {
	return c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

func initializing(pod *corev1.Pod, now time.Time) bool {
	return !conditionTrue(pod, corev1.PodReady) &&
		pod.Status.StartTime != nil && now.Sub(pod.Status.StartTime.Time) < startupGrace
}

func conditionTrue(pod *corev1.Pod, t corev1.PodConditionType) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == t {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// sizes applies the API server's rule that an omitted request equals the limit.
func sizes(r corev1.ResourceRequirements) map[decision.Resource]decision.Size {
	req, lim := amounts(r.Requests), amounts(r.Limits)
	out := map[decision.Resource]decision.Size{}
	for _, res := range []decision.Resource{decision.CPU, decision.Memory} {
		size := decision.Size{Request: req[res], Limit: lim[res]}
		if _, ok := req[res]; !ok {
			size.Request = size.Limit
		}
		out[res] = size
	}
	return out
}

func amounts(list corev1.ResourceList) map[decision.Resource]int64 {
	out := map[decision.Resource]int64{}
	if q, ok := list[corev1.ResourceCPU]; ok {
		out[decision.CPU] = q.MilliValue()
	}
	if q, ok := list[corev1.ResourceMemory]; ok {
		out[decision.Memory] = q.Value()
	}
	return out
}

func restartOnResize(c corev1.Container) map[decision.Resource]bool {
	out := map[decision.Resource]bool{}
	for _, p := range c.ResizePolicy {
		if p.RestartPolicy == corev1.RestartContainer {
			out[decision.Resource(p.ResourceName)] = true
		}
	}
	return out
}
