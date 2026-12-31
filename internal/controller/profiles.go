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
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	autoscalev1 "example.io/auto-resize-controller/api/v1"
	"example.io/auto-resize-controller/internal/decision"
	"example.io/auto-resize-controller/internal/profile"
)

const (
	defaultProfileDays = 14
	// profileSaveEvery is how often new peaks are written. A restart loses at most this
	// much. A new verdict or manifest is written at the next check.
	profileSaveEvery = 10 * time.Minute
	profileCheck     = time.Minute
	// maxProfileWrites per evaluation, so that saving hundreds of profiles at the first
	// start does not hold up resizing.
	maxProfileWrites = 10

	deploymentKind     = "Deployment"
	revisionAnnotation = "deployment.kubernetes.io/revision"
)

// profileStore holds the profiles of all Deployments.
type profileStore struct {
	entries map[types.NamespacedName]*profileEntry // nil until loaded
	// retryAt is when loading is tried again.
	retryAt time.Time
}

type profileEntry struct {
	history *profile.Profile
	// owner is the UID of the Deployment in the saved object. Empty when there is none.
	owner   types.UID
	saved   autoscalev1.WorkloadProfileStatus
	savedAt time.Time
	checkAt time.Time
}

// deployment is what one evaluation knows about a Deployment.
type deployment struct {
	owner  metav1.OwnerReference
	newest *appsv1.ReplicaSet
	hpa    scaler
	pods   []decision.Pod // of all its ReplicaSets
}

// deploymentOf returns the Deployment that owns the ReplicaSet.
func deploymentOf(rs *appsv1.ReplicaSet) (types.NamespacedName, metav1.OwnerReference, bool) {
	owner := metav1.GetControllerOf(rs)
	if owner == nil || owner.Kind != deploymentKind {
		return types.NamespacedName{}, metav1.OwnerReference{}, false
	}
	return types.NamespacedName{Namespace: rs.Namespace, Name: owner.Name}, *owner, true
}

func addToDeployment(all map[types.NamespacedName]*deployment, rs *appsv1.ReplicaSet, hpa scaler, pods []decision.Pod) {
	key, owner, ok := deploymentOf(rs)
	if !ok {
		return
	}
	d := all[key]
	if d == nil {
		d = &deployment{}
		all[key] = d
	}
	if d.newest == nil || newer(rs, d.newest) {
		d.owner, d.newest, d.hpa = owner, rs, hpa
	}
	d.pods = append(d.pods, pods...)
}

// newer compares revisions rather than ages, because a rollback reuses an old ReplicaSet.
func newer(a, b *appsv1.ReplicaSet) bool {
	revision := func(rs *appsv1.ReplicaSet) int64 {
		n, _ := strconv.ParseInt(rs.Annotations[revisionAnnotation], 10, 64)
		return n
	}
	return cmp.Or(cmp.Compare(revision(a), revision(b)),
		a.CreationTimestamp.Compare(b.CreationTimestamp.Time)) > 0
}

// updateProfiles records the usage of this evaluation and saves the profiles that are
// due. Its failures never affect resizing.
func (r *ClusterAutoResizeReconciler) updateProfiles(
	ctx context.Context, spec autoscalev1.ClusterAutoResizeSpec, cfg decision.Config,
	deployments map[types.NamespacedName]*deployment, replicaSets []appsv1.ReplicaSet, now time.Time,
) {
	days := defaultProfileDays
	if spec.ProfileDays != nil {
		days = int(*spec.ProfileDays)
	}
	if days <= 0 || r.ProfileReader == nil {
		r.profiles = profileStore{}
		return
	}
	if !r.loadProfiles(ctx, now) {
		return
	}
	log := logf.FromContext(ctx)
	writes := 0
	for key, d := range deployments {
		if d.newest.Spec.Template.Spec.Resources != nil {
			continue // Pod-level resources are not managed.
		}
		e := r.profiles.entries[key]
		if e == nil {
			e = &profileEntry{history: profile.New()}
			r.profiles.entries[key] = e
		}
		e.history.Observe(now, d.pods)
		if now.Before(e.checkAt) || writes >= maxProfileWrites {
			continue
		}
		e.checkAt = now.Add(profileCheck)
		e.history.Prune(now, days)
		status := e.history.Status(now, profilePolicy(spec, cfg, d.hpa, days), manifestOf(d.newest))
		moved := e.owner != d.owner.UID
		if !moved && (apiequality.Semantic.DeepEqual(status, e.saved) ||
			sameManifest(status, e.saved) && now.Sub(e.savedAt) < profileSaveEvery) {
			continue
		}
		writes++
		if err := r.saveProfile(ctx, key, d.owner, moved, status); err != nil {
			e.checkAt = now.Add(profileSaveEvery)
			if apierrors.IsNotFound(err) { // Someone deleted it. It is created again at the next check.
				e.owner, e.checkAt = "", now.Add(profileCheck)
				continue
			}
			log.Error(err, "Could not save WorkloadProfile", "namespace", key.Namespace, "deployment", key.Name)
			continue
		}
		e.owner, e.saved, e.savedAt = d.owner.UID, status, now
	}

	// A Deployment that is not managed at the moment keeps its history.
	exists := map[types.NamespacedName]bool{}
	for i := range replicaSets {
		if key, _, ok := deploymentOf(&replicaSets[i]); ok {
			exists[key] = true
		}
	}
	for key := range r.profiles.entries {
		if !exists[key] {
			delete(r.profiles.entries, key)
		}
	}
}

// loadProfiles reads what an earlier leader has saved. Until that worked nothing is
// recorded, as saving would overwrite the history.
func (r *ClusterAutoResizeReconciler) loadProfiles(ctx context.Context, now time.Time) bool {
	if r.profiles.entries != nil {
		return true
	}
	if now.Before(r.profiles.retryAt) {
		return false
	}
	var list autoscalev1.WorkloadProfileList
	if err := r.ProfileReader.List(ctx, &list); err != nil {
		r.profiles.retryAt = now.Add(profileSaveEvery)
		logf.FromContext(ctx).Error(err, "Could not load WorkloadProfiles, resizing goes on without them. "+
			"Helm does not install new CRDs on an upgrade, see the README")
		return false
	}
	r.profiles.entries = map[types.NamespacedName]*profileEntry{}
	for i := range list.Items {
		p := &list.Items[i]
		e := &profileEntry{history: profile.Load(p.Status), saved: p.Status}
		if owner := metav1.GetControllerOf(p); owner != nil {
			e.owner = owner.UID
		}
		r.profiles.entries[client.ObjectKeyFromObject(p)] = e
	}
	return true
}

// saveProfile writes the status. With create the object is new, or belonged to an earlier
// Deployment of the same name.
func (r *ClusterAutoResizeReconciler) saveProfile(
	ctx context.Context, key types.NamespacedName, owner metav1.OwnerReference, create bool,
	status autoscalev1.WorkloadProfileStatus,
) error {
	object := &autoscalev1.WorkloadProfile{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	if create {
		// blockOwnerDeletion would need more permissions.
		isController := true
		owners := []metav1.OwnerReference{{
			APIVersion: owner.APIVersion, Kind: owner.Kind, Name: owner.Name, UID: owner.UID, Controller: &isController,
		}}
		created := object.DeepCopy()
		created.OwnerReferences = owners
		err := r.Create(ctx, created)
		if apierrors.IsAlreadyExists(err) {
			// Compared with an object without owners, so the patch contains all of them.
			created.ResourceVersion = ""
			err = r.Patch(ctx, created, client.MergeFrom(object))
		}
		if err != nil {
			return fmt.Errorf("creating the object: %w", err)
		}
	}
	// daysObserved is the only field that is always present, so a merge patch would keep
	// what is gone from the others. A JSON patch replaces the whole status.
	patch, err := json.Marshal([]map[string]any{{"op": "add", "path": "/status", "value": status}})
	if err != nil {
		return err
	}
	return r.Status().Patch(ctx, object, client.RawPatch(types.JSONPatchType, patch))
}

// sameManifest reports whether the verdict, the requests and the limits are unchanged.
func sameManifest(a, b autoscalev1.WorkloadProfileStatus) bool {
	return a.Verdict == b.Verdict && slices.EqualFunc(a.Containers, b.Containers,
		func(a, b autoscalev1.ContainerProfile) bool {
			same := apiequality.Semantic.DeepEqual
			return a.Name == b.Name && same(a.CPU.Request, b.CPU.Request) && same(a.CPU.Limit, b.CPU.Limit) &&
				same(a.Memory.Request, b.Memory.Request) && same(a.Memory.Limit, b.Memory.Limit)
		})
}

func manifestOf(rs *appsv1.ReplicaSet) []decision.Container {
	containers := longRunning(&rs.Spec.Template.Spec)
	out := make([]decision.Container, 0, len(containers))
	for _, c := range containers {
		out = append(out, decision.Container{Name: c.Name, Base: sizes(c.Resources)})
	}
	return out
}

// profilePolicy uses the same target as optimization: a request sized for a higher
// utilization than the HPA's target would add replicas.
func profilePolicy(spec autoscalev1.ClusterAutoResizeSpec, cfg decision.Config, hpa scaler, days int) profile.Policy {
	out := profile.Policy{
		Days:    days,
		Target:  map[decision.Resource]int64{},
		Minimum: map[decision.Resource]int64{decision.CPU: 10, decision.Memory: 32 << 20},
	}
	if o := spec.Optimize; o != nil {
		out.Minimum[decision.CPU] = max(o.Minimum.CPU.MilliValue(), 1)
		out.Minimum[decision.Memory] = max(o.Minimum.Memory.Value(), 1<<20)
	}
	for _, r := range []decision.Resource{decision.CPU, decision.Memory} {
		out.Target[r] = cfg.TargetUtilization
		if t := hpa.TargetUtilization[r]; t > 0 {
			out.Target[r] = min(out.Target[r], t)
		}
	}
	return out
}
