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

// Package v1 holds the webhook that gives new pods the size learned for them.
package v1

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	autoscalev1 "example.io/auto-resize-controller/api/v1"
	"example.io/auto-resize-controller/internal/controller"
)

var podlog = ctrl.Log.WithName("webhook")

// SetupPodWebhookWithManager registers the webhook for Pod in the manager. The Helm chart
// holds its configuration, with failurePolicy Ignore.
func SetupPodWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &corev1.Pod{}).
		WithDefaulter(&PodDefaulter{Reader: mgr.GetClient()}).
		Complete()
}

// PodDefaulter raises the memory of new pods whose ReplicaSet needs more than its
// manifest says. All other pods pass unchanged.
type PodDefaulter struct {
	client.Reader
}

// Default never returns an error: no pod may be kept from starting because of this webhook.
func (d *PodDefaulter) Default(ctx context.Context, pod *corev1.Pod) error {
	namespace := pod.Namespace
	if req, err := admission.RequestFromContext(ctx); err == nil {
		namespace = req.Namespace
	}
	var policy autoscalev1.ClusterAutoResize
	if err := d.Get(ctx, types.NamespacedName{Name: "default"}, &policy); err != nil {
		if client.IgnoreNotFound(err) != nil {
			podlog.Error(err, "Could not read the policy, the Pod starts with its manifest's size", "namespace", namespace)
		}
		return nil
	}
	for _, l := range controller.ApplyLearned(&policy, namespace, pod) {
		podlog.Info("Gave a new Pod the learned size", "namespace", namespace, "replicaSet", l.ReplicaSet,
			"container", l.Container, "memoryRequest", l.MemoryRequest.String(), "memoryLimit", l.MemoryLimit.String())
	}
	return nil
}
