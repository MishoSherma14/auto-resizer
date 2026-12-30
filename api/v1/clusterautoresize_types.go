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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Mode selects whether decisions are applied. The controller acts on its own by default.
// +kubebuilder:validation:Enum=DryRun;Resize
type Mode string

const (
	// ModeDryRun only logs what would be done.
	ModeDryRun Mode = "DryRun"
	// ModeResize resizes running pods in place.
	ModeResize Mode = "Resize"
)

// PodMaximum is the most one pod may be given, summed over its containers.
type PodMaximum struct {
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// ContainerMinimum is the least a container's request may be lowered to.
type ContainerMinimum struct {
	// +kubebuilder:default="10m"
	// +optional
	CPU resource.Quantity `json:"cpu,omitempty"`
	// +kubebuilder:default="32Mi"
	// +optional
	Memory resource.Quantity `json:"memory,omitempty"`
}

// Optimize controls lowering requests below the manifest when usage shows that a
// workload was given too much. Limits are left alone.
type Optimize struct {
	// enabled turns optimization on.
	// +required
	Enabled bool `json:"enabled"`

	// window is how much uninterrupted usage history is needed first. The highest usage
	// in it decides the size, so it should cover a full load cycle.
	// +kubebuilder:default="24h"
	// +optional
	Window *metav1.Duration `json:"window,omitempty"`

	// minimum is the least a request may be lowered to.
	// +kubebuilder:default={}
	// +optional
	Minimum ContainerMinimum `json:"minimum,omitempty"`
}

// ClusterAutoResizeSpec is the cluster-wide resize policy.
type ClusterAutoResizeSpec struct {
	// mode is Resize, or DryRun to only log what would be done.
	// +kubebuilder:default=Resize
	// +optional
	Mode Mode `json:"mode,omitempty"`

	// targetUtilization is the usage, in percent of the request, above which a pod grows.
	// +kubebuilder:default=80
	// +kubebuilder:validation:Minimum=50
	// +kubebuilder:validation:Maximum=95
	// +optional
	TargetUtilization int32 `json:"targetUtilization,omitempty"`

	// scaleUpAfter is how long CPU must stay above the target while the pods still cope.
	// CPU beyond the request, CPU with the HPA at its maximum, and memory do not wait.
	// +kubebuilder:default="30s"
	// +optional
	ScaleUpAfter *metav1.Duration `json:"scaleUpAfter,omitempty"`

	// scaleDownAfter is how long usage must stay below 40% before each shrink step.
	// +kubebuilder:default="30m"
	// +optional
	ScaleDownAfter *metav1.Duration `json:"scaleDownAfter,omitempty"`

	// maxPerPod is an optional cap on what one pod may be given. Without it only the room
	// on the node limits growth.
	// +optional
	MaxPerPod *PodMaximum `json:"maxPerPod,omitempty"`

	// maxGrowthFactor is an optional cap on a container's request, as a multiple of its
	// manifest value.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxGrowthFactor *int32 `json:"maxGrowthFactor,omitempty"`

	// maxReplicasFactor is an optional cap on an HPA's maxReplicas, as a multiple of its
	// original value. The controller raises maxReplicas one at a time once no pod can get
	// more CPU. 1 leaves HPAs alone.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxReplicasFactor *int32 `json:"maxReplicasFactor,omitempty"`

	// nodeReservePercent is the share of each node's allocatable CPU and memory that
	// growing pods never take, so that other pods can still be started there. An HPA's
	// maxReplicas is not raised either when only the reserve is left. 10 when omitted,
	// 0 turns it off.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=50
	// +optional
	NodeReservePercent *int32 `json:"nodeReservePercent,omitempty"`

	// optimize lowers oversized requests below the manifest. Off when omitted.
	// +optional
	Optimize *Optimize `json:"optimize,omitempty"`

	// includeNamespaces, when not empty, are the only namespaces that are managed.
	// +listType=set
	// +optional
	IncludeNamespaces []string `json:"includeNamespaces,omitempty"`

	// excludeNamespaces are never touched. kube-system, kube-public and kube-node-lease
	// are always excluded, and so are pods with a system-*-critical priority class.
	// +listType=set
	// +optional
	ExcludeNamespaces []string `json:"excludeNamespaces,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'default'",message="only one ClusterAutoResize may exist, named default"
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.mode`

// ClusterAutoResize is the single, cluster-wide policy object. It has no status:
// decisions are reported in the controller's log.
type ClusterAutoResize struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ClusterAutoResize
	// +required
	Spec ClusterAutoResizeSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// ClusterAutoResizeList contains a list of ClusterAutoResize
type ClusterAutoResizeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ClusterAutoResize `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ClusterAutoResize{}, &ClusterAutoResizeList{})
		return nil
	})
}
