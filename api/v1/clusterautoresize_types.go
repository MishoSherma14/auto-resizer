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

// Mode selects whether decisions are applied.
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
	// +required
	CPU resource.Quantity `json:"cpu"`
	// +required
	Memory resource.Quantity `json:"memory"`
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
	// mode is DryRun (log only) or Resize.
	// +kubebuilder:default=DryRun
	// +optional
	Mode Mode `json:"mode,omitempty"`

	// targetUtilization is the usage, in percent of the request, above which a pod grows.
	// +kubebuilder:default=80
	// +kubebuilder:validation:Minimum=50
	// +kubebuilder:validation:Maximum=95
	// +optional
	TargetUtilization int32 `json:"targetUtilization,omitempty"`

	// scaleUpAfter is how long CPU must stay above the target. Memory grows at once.
	// +kubebuilder:default="30s"
	// +optional
	ScaleUpAfter *metav1.Duration `json:"scaleUpAfter,omitempty"`

	// scaleDownAfter is how long usage must stay below 40% before each shrink step.
	// +kubebuilder:default="30m"
	// +optional
	ScaleDownAfter *metav1.Duration `json:"scaleDownAfter,omitempty"`

	// maxPerPod caps what one pod may be given.
	// +required
	MaxPerPod PodMaximum `json:"maxPerPod"`

	// maxGrowthFactor caps a container's request at this multiple of its manifest value.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +required
	MaxGrowthFactor int32 `json:"maxGrowthFactor"`

	// optimize lowers oversized requests below the manifest. Off when omitted.
	// +optional
	Optimize *Optimize `json:"optimize,omitempty"`

	// excludeNamespaces are never touched. kube-system is always excluded.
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
