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
	"fmt"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

	// startupGrace is how long a pod that is not ready is presumed to be starting.
	startupGrace = 5 * time.Minute
)

// policyConfig validates what the CRD schema cannot express.
func policyConfig(spec autoscalev1.ClusterAutoResizeSpec) (decision.Config, error) {
	cfg := decision.Config{
		TargetUtilization: int64(spec.TargetUtilization),
		ScaleUpAfter:      30 * time.Second,
		ScaleDownAfter:    30 * time.Minute,
		MaxPerPod: map[decision.Resource]int64{
			decision.CPU:    spec.MaxPerPod.CPU.MilliValue(),
			decision.Memory: spec.MaxPerPod.Memory.Value(),
		},
		MaxGrowthFactor: int64(spec.MaxGrowthFactor),
		MaxSampleAge:    maxSampleAge,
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
	switch {
	case cfg.MaxPerPod[decision.CPU] <= 0 || cfg.MaxPerPod[decision.Memory] <= 0:
		return cfg, fmt.Errorf("maxPerPod.cpu and maxPerPod.memory must be positive")
	case cfg.MaxGrowthFactor < 1:
		return cfg, fmt.Errorf("maxGrowthFactor must be at least 1")
	case cfg.ScaleUpAfter < 0 || cfg.ScaleDownAfter < 0:
		return cfg, fmt.Errorf("scaleUpAfter and scaleDownAfter must not be negative")
	}
	return cfg, nil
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

// indexHPAs indexes the HPAs by their target. An HPA without a CPU metric will not
// react to CPU load, so for the CPU rule it does not exist.
func indexHPAs(hpas []autoscalingv2.HorizontalPodAutoscaler) map[targetKey]decision.HPA {
	out := map[targetKey]decision.HPA{}
	for i := range hpas {
		h := &hpas[i]
		ref := h.Spec.ScaleTargetRef
		out[targetKey{h.Namespace, ref.Kind, ref.Name}] = decision.HPA{
			Exists:            scalesOnCPU(h),
			AtMax:             h.Status.CurrentReplicas >= h.Spec.MaxReplicas,
			TargetUtilization: utilizationTargets(h),
		}
	}
	return out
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
func hpaFor(rs *appsv1.ReplicaSet, hpas map[targetKey]decision.HPA) decision.HPA {
	if owner := metav1.GetControllerOf(rs); owner != nil {
		return hpas[targetKey{rs.Namespace, owner.Kind, owner.Name}]
	}
	return hpas[targetKey{rs.Namespace, "ReplicaSet", rs.Name}]
}

func resizable(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil &&
		pod.Spec.Resources == nil // Pod-level resources follow different resize rules.
}

func snapshotPod(rs *appsv1.ReplicaSet, pod *corev1.Pod, m *metricsv1beta1.PodMetrics, now time.Time) decision.Pod {
	out := decision.Pod{
		Name:          pod.Name,
		Initializing:  initializing(pod, now),
		ResizePending: conditionTrue(pod, corev1.PodResizePending),
		Guaranteed:    pod.Status.QOSClass == corev1.PodQOSGuaranteed,
	}
	usage := map[string]corev1.ResourceList{}
	if m != nil {
		out.SampleTime = m.Timestamp.Time
		for _, c := range m.Containers {
			usage[c.Name] = c.Usage
		}
	}
	base := map[string]corev1.ResourceRequirements{}
	for _, c := range longRunning(&rs.Spec.Template.Spec) {
		base[c.Name] = c.Resources
	}
	for _, c := range longRunning(&pod.Spec) {
		out.Containers = append(out.Containers, decision.Container{
			Name:            c.Name,
			Current:         sizes(c.Resources),
			Base:            sizes(base[c.Name]),
			Usage:           amounts(usage[c.Name]),
			RestartOnResize: restartOnResize(c),
		})
	}
	return out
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
