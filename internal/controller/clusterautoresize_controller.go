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
	"encoding/json"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	autoscalev1 "example.io/auto-resize-controller/api/v1"
	"example.io/auto-resize-controller/internal/decision"
)

// interval is the time between two evaluations of the cluster. It is shorter than the
// usual metrics resolution, so that a new sample or an OOM kill is acted on quickly.
const interval = 5 * time.Second

// ClusterAutoResizeReconciler evaluates every ReplicaSet in the cluster on a fixed
// interval while the policy object exists. It resizes running pods through the pods/resize
// subresource and, as a last resort, raises an HPA's maxReplicas.
//
// Timers live in memory. After a restart or a leader change they start over, which
// delays a resize but never causes one.
type ClusterAutoResizeReconciler struct {
	client.Client
	// MetricsReader reads metrics.k8s.io, which cannot be watched and so not cached.
	MetricsReader client.Reader
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// RecreatePods allows replacing pods that cannot be helped in place. It needs the pod
	// webhook, which gives the new pod its size.
	RecreatePods bool

	// ProfileReader reads the saved WorkloadProfiles once, at the start. It must not be a
	// cache. Nil turns profiles off.
	ProfileReader client.Reader

	workloads map[types.UID]*tracked
	profiles  profileStore
}

// tracked is what is remembered about one ReplicaSet between evaluations.
type tracked struct {
	state decision.State
	// dryRunState means that the state comes from a DryRun evaluation.
	dryRunState bool
	// notes and dryRun hold what was already logged, so it is not repeated every tick.
	notes  map[decision.Note]bool
	dryRun map[changeKey]decision.Size
	// evictedAt is when a pod was last evicted.
	evictedAt time.Time
}

type changeKey struct {
	pod, container string
	resource       decision.Resource
}

// +kubebuilder:rbac:groups=autoscale.example.io,resources=clusterautoresizes,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list;watch
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/resize,verbs=patch
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups=autoscale.example.io,resources=clusterautoresizes/status,verbs=patch
// +kubebuilder:rbac:groups=autoscale.example.io,resources=workloadprofiles,verbs=list;create;patch
// +kubebuilder:rbac:groups=autoscale.example.io,resources=workloadprofiles/status,verbs=patch
// +kubebuilder:rbac:groups=metrics.k8s.io,resources=pods,verbs=get;list

// Reconcile evaluates the whole cluster once and schedules the next evaluation.
// Failures are logged and retried on the next interval rather than returned, because
// exponential backoff would leave the cluster unwatched for minutes.
func (r *ClusterAutoResizeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Not the request's logger: it carries an empty "namespace" key, which would
	// clash with the workload's.
	log := ctrl.Log.WithName("autoresize")
	ctx = logf.IntoContext(ctx, log)

	var policy autoscalev1.ClusterAutoResize
	if err := r.Get(ctx, req.NamespacedName, &policy); err != nil {
		if client.IgnoreNotFound(err) == nil {
			r.workloads, r.profiles = nil, profileStore{}
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	cfg, err := policyConfig(policy.Spec)
	if err != nil {
		log.Error(err, "Invalid policy, nothing is evaluated until it is fixed")
		return ctrl.Result{}, nil
	}
	if err := r.evaluateCluster(ctx, &policy, cfg); err != nil {
		// A gap breaks the "continuously above" evidence, so all timers start over.
		// The usage history stays; it accounts for gaps itself.
		for _, t := range r.workloads {
			t.state = t.state.WithoutTimers()
		}
		log.Error(err, "Evaluation failed, nothing was changed")
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}

func (r *ClusterAutoResizeReconciler) evaluateCluster(
	ctx context.Context, policy *autoscalev1.ClusterAutoResize, cfg decision.Config,
) error {
	spec := policy.Spec
	var replicaSets appsv1.ReplicaSetList
	var pods corev1.PodList
	var nodes corev1.NodeList
	var hpas autoscalingv2.HorizontalPodAutoscalerList
	var metrics metricsv1beta1.PodMetricsList
	if err := r.List(ctx, &replicaSets); err != nil {
		return fmt.Errorf("listing ReplicaSets: %w", err)
	}
	if err := r.List(ctx, &pods); err != nil {
		return fmt.Errorf("listing pods: %w", err)
	}
	if err := r.List(ctx, &nodes); err != nil {
		return fmt.Errorf("listing nodes: %w", err)
	}
	if err := r.List(ctx, &hpas); err != nil {
		return fmt.Errorf("listing HPAs: %w", err)
	}
	// Without metrics the rules leave everything alone, except that an OOM kill is still
	// answered. That needs only the pod's status.
	metricsErr := r.MetricsReader.List(ctx, &metrics)
	if metricsErr != nil {
		metrics.Items = nil
		logf.FromContext(ctx).Error(metricsErr, "Reading metrics.k8s.io failed, only OOM kills are acted on")
	}

	podsByOwner := map[types.UID][]*corev1.Pod{}
	for i := range pods.Items {
		if owner := metav1.GetControllerOf(&pods.Items[i]); owner != nil {
			podsByOwner[owner.UID] = append(podsByOwner[owner.UID], &pods.Items[i])
		}
	}
	metricsByPod := map[types.NamespacedName]*metricsv1beta1.PodMetrics{}
	for i := range metrics.Items {
		metricsByPod[client.ObjectKeyFromObject(&metrics.Items[i])] = &metrics.Items[i]
	}
	hpaByTarget := indexHPAs(hpas.Items)
	managed := namespaceFilter(spec)
	free := freeByNode(nodes.Items, pods.Items)
	allocatable := allocatableByNode(nodes.Items)

	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	r.forgetLearned(ctx, policy, replicaSets.Items)
	previous := r.workloads
	r.workloads = map[types.UID]*tracked{}
	deployments := map[types.NamespacedName]*deployment{}
	defer func() { r.updateProfiles(ctx, spec, cfg, deployments, replicaSets.Items, now) }()
	for i := range replicaSets.Items {
		rs := &replicaSets.Items[i]
		if !managed(rs.Namespace) || systemCritical(rs) || optedOut(rs) {
			continue
		}
		hpa := hpaFor(rs, hpaByTarget)
		if hpa.Exists && hpa.AtMax {
			hpa.NoRoom = !roomForReplica(&rs.Spec.Template, nodes.Items, free, cfg.NodeReservePercent)
		}
		w := decision.Workload{HPA: hpa.HPA, Free: free, Allocatable: allocatable}
		live := map[string]*corev1.Pod{}
		learned := learnedRequests(policy, rs.UID)
		for _, pod := range podsByOwner[rs.UID] {
			if resizable(pod) {
				live[pod.Name] = pod
				w.Pods = append(w.Pods, snapshotPod(rs, pod, metricsByPod[client.ObjectKeyFromObject(pod)], learned, now))
			}
		}
		addToDeployment(deployments, rs, hpa, w.Pods)
		if len(w.Pods) == 0 {
			continue
		}

		t := previous[rs.UID]
		if t == nil {
			t = &tracked{dryRun: map[changeKey]decision.Size{}}
		}
		r.workloads[rs.UID] = t
		dryRun := spec.Mode == autoscalev1.ModeDryRun
		if t.dryRunState { // Nothing was raised, so no kill since then can prove that raising does not help.
			t.state = t.state.WithoutAnswers()
		}
		t.dryRunState = dryRun
		var result decision.Result
		result, t.state = decision.Evaluate(cfg, now, w, t.state)

		log := logf.FromContext(ctx).WithValues("namespace", rs.Namespace, "replicaSet", rs.Name)
		if metricsErr == nil { // Otherwise every workload would report the same thing.
			t.reportNotes(log, result.Notes)
		}
		for _, c := range result.Changes { // The next workload sees what is left.
			if room, ok := free[live[c.Pod].Spec.NodeName]; ok {
				room[c.Resource] -= c.To.Request - c.From.Request
			}
		}
		if result.HPA != "" {
			r.scale(logf.IntoContext(ctx, log), hpa, result.HPA, dryRun)
		}
		if !dryRun {
			r.resize(logf.IntoContext(ctx, log), live, result.Changes)
		} else {
			t.reportDryRun(log, result.Changes)
		}
		if r.RecreatePods && !dryRun && len(result.Recreate) > 0 {
			hasRoom := func(template *corev1.PodTemplateSpec) bool {
				return roomForReplica(template, nodes.Items, free, max(cfg.NodeReservePercent, 1))
			}
			r.recreate(logf.IntoContext(ctx, log), policy, t, rs, podsByOwner[rs.UID], result.Recreate[0], hasRoom, now)
		}
	}
	return nil
}

// scale changes the HPA's maxReplicas, or only its annotations for HPARelease.
func (r *ClusterAutoResizeReconciler) scale(
	ctx context.Context, hpa scaler, action decision.HPAAction, dryRun bool,
) {
	log := logf.FromContext(ctx).WithValues("hpa", hpa.object.Name, "action", action)
	patch, target, err := hpaPatch(hpa, action)
	log = log.WithValues("maxReplicasFrom", hpa.MaxReplicas, "maxReplicasTo", target)
	if dryRun {
		log.Info("DryRun: would change HPA")
		return
	}
	if err == nil {
		object := &autoscalingv2.HorizontalPodAutoscaler{
			ObjectMeta: metav1.ObjectMeta{Namespace: hpa.object.Namespace, Name: hpa.object.Name},
		}
		err = r.Patch(ctx, object, client.RawPatch(types.MergePatchType, patch))
	}
	if err != nil {
		log.Error(err, "HPA change rejected")
		return
	}
	log.Info("Changed HPA")
}

// resize sends one patch per pod and resource, so that a rejected memory change does
// not hold back CPU.
func (r *ClusterAutoResizeReconciler) resize(
	ctx context.Context, pods map[string]*corev1.Pod, changes []decision.Change,
) {
	log := logf.FromContext(ctx)
	type patchKey struct {
		pod      string
		resource decision.Resource
	}
	grouped := map[patchKey][]decision.Change{}
	var order []patchKey
	for _, c := range changes {
		k := patchKey{c.Pod, c.Resource}
		if grouped[k] == nil {
			order = append(order, k)
		}
		grouped[k] = append(grouped[k], c)
	}
	for _, k := range order {
		pod := pods[k.pod]
		patch, err := resizePatch(pod, grouped[k])
		if err == nil {
			target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name}}
			err = r.SubResource("resize").Patch(ctx, target, client.RawPatch(types.StrategicMergePatchType, patch))
		}
		for _, c := range grouped[k] {
			if err != nil {
				log.Error(err, "Resize rejected", describe(c)...)
			} else {
				log.Info("Resized", describe(c)...)
			}
		}
	}
}

// resizePatch names the pod's UID, so a pod recreated under the same name is not touched.
func resizePatch(pod *corev1.Pod, changes []decision.Change) ([]byte, error) {
	sidecars := sets.New[string]()
	for _, c := range pod.Spec.InitContainers {
		sidecars.Insert(c.Name)
	}
	spec := map[string][]map[string]any{}
	for _, c := range changes {
		res := map[string]any{"requests": map[string]string{string(c.Resource): format(c.Resource, c.To.Request)}}
		if c.To.Limit > 0 {
			res["limits"] = map[string]string{string(c.Resource): format(c.Resource, c.To.Limit)}
		}
		field := "containers"
		if sidecars.Has(c.Container) {
			field = "initContainers"
		}
		spec[field] = append(spec[field], map[string]any{"name": c.Container, "resources": res})
	}
	return json.Marshal(map[string]any{
		"metadata": map[string]any{"uid": pod.UID},
		"spec":     spec,
	})
}

func (t *tracked) reportNotes(log logr.Logger, notes []decision.Note) {
	current := map[decision.Note]bool{}
	for _, n := range notes {
		current[n] = true
		if t.notes[n] {
			continue
		}
		log.Info(noteText[n.Code], "reason", n.Code, "pod", n.Pod, "container", n.Container, "resource", n.Resource)
	}
	t.notes = current
}

var noteText = map[decision.NoteCode]string{
	decision.NoteAtCap:               "Workload needs more than maxPerPod or maxGrowthFactor allows",
	decision.NoteNodeFull:            "Node has no room for the growth this pod needs",
	decision.NoteNoBase:              "Container is not managed: its manifest has no request for this resource",
	decision.NoteRestartPolicy:       "Container is not resized: its resizePolicy would restart it",
	decision.NoteResizePending:       "Node has no room for the resize",
	decision.NoteReplicasAtCap:       "No pod can get more CPU and maxReplicasFactor allows no more replicas",
	decision.NoteHPAChangedElsewhere: "maxReplicas was changed by someone else after the controller raised it",
	decision.NotePinnedLimit:         "Container is not optimized: its manifest sets the limit equal to the request",
	decision.NoteNoMetrics:           "No fresh metrics, workload is left alone",
	decision.NoteGrowthNoHelp:        "Container is still OOMKilled after its memory was raised, the growth is taken back",
	decision.NoteReplicasNoHelp:      "More replicas did not lower the CPU usage per pod, maxReplicas is not raised further",
	decision.NoteClusterFull:         "No node has room for another replica outside its reserve",
}

func (t *tracked) reportDryRun(log logr.Logger, changes []decision.Change) {
	for _, c := range changes {
		k := changeKey{c.Pod, c.Container, c.Resource}
		if t.dryRun[k] != c.To {
			t.dryRun[k] = c.To
			log.Info("DryRun: would resize", describe(c)...)
		}
	}
}

func describe(c decision.Change) []any {
	out := []any{
		"pod", c.Pod, "container", c.Container, "resource", c.Resource,
		"usage", format(c.Resource, c.Usage),
		"requestFrom", format(c.Resource, c.From.Request), "requestTo", format(c.Resource, c.To.Request),
		"limitFrom", format(c.Resource, c.From.Limit), "limitTo", format(c.Resource, c.To.Limit),
	}
	if c.OOMKilled {
		out = append(out, "cause", "OOMKilled")
	}
	if c.Reverted {
		out = append(out, "cause", decision.NoteGrowthNoHelp)
	}
	if c.Goal > 0 {
		out = append(out, "requestGoal", format(c.Resource, c.Goal))
	}
	return out
}

func format(r decision.Resource, v int64) string {
	if r == decision.CPU {
		return resource.NewMilliQuantity(v, resource.DecimalSI).String()
	}
	return resource.NewQuantity(v, resource.BinarySI).String()
}

// SetupWithManager sets up the controller with the Manager.
func (r *ClusterAutoResizeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&autoscalev1.ClusterAutoResize{}).
		Named("clusterautoresize").
		Complete(r)
}
