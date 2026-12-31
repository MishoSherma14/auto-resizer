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

// Verdict is what the profile says about the manifest's requests.
// +kubebuilder:validation:Enum=Risk;NoRequest;Oversized;Learning;OK
type Verdict string

const (
	// VerdictRisk: the workload has used clearly more than its manifest reserves, or came close to
	// or over a limit.
	VerdictRisk Verdict = "Risk"
	// VerdictNoRequest: the manifest has no request, so nothing is reserved.
	VerdictNoRequest Verdict = "NoRequest"
	// VerdictOversized: the workload needs much less than its manifest reserves.
	VerdictOversized Verdict = "Oversized"
	// VerdictLearning: there is no risk so far, but too little history to say more.
	VerdictLearning Verdict = "Learning"
	// VerdictOK: the requests fit.
	VerdictOK Verdict = "OK"
)

// ResourceSummary sums one resource over the containers of a pod.
type ResourceSummary struct {
	// request is what the manifest asks for.
	// +optional
	Request *resource.Quantity `json:"request,omitempty"`
	// peak is the highest usage.
	// +optional
	Peak *resource.Quantity `json:"peak,omitempty"`
	// suggested is the request that the history supports.
	// +optional
	Suggested *resource.Quantity `json:"suggested,omitempty"`
}

// ResourceProfile is one resource of one container.
type ResourceProfile struct {
	ResourceSummary `json:",inline"`

	// limit is the manifest's.
	// +optional
	Limit *resource.Quantity `json:"limit,omitempty"`
	// suggestedLimit is set only when the present limit is too low, for the usage or for
	// the suggested request.
	// +optional
	SuggestedLimit *resource.Quantity `json:"suggestedLimit,omitempty"`
	// +required
	Verdict Verdict `json:"verdict"`
	// message explains a Risk.
	// +optional
	Message string `json:"message,omitempty"`
}

// DailyPeak is the highest usage of one container on one day, whichever the pod.
type DailyPeak struct {
	// date is the day in UTC, as 2026-01-31.
	// +required
	Date string `json:"date"`
	// cpu is the highest average over five minutes.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// memory is the highest sample.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
	// oomKilledAt is the highest memory limit at which the container was OOMKilled,
	// or 1 if it had none.
	// +optional
	OOMKilledAt *resource.Quantity `json:"oomKilledAt,omitempty"`
}

// ContainerProfile is the profile of one container.
type ContainerProfile struct {
	// +required
	Name string `json:"name"`
	// +required
	CPU ResourceProfile `json:"cpu"`
	// +required
	Memory ResourceProfile `json:"memory"`
	// history holds the days of the policy's profileDays, oldest first.
	// +listType=atomic
	// +optional
	History []DailyPeak `json:"history,omitempty"`
}

// WorkloadProfileStatus is written by the controller only.
type WorkloadProfileStatus struct {
	// verdict is the most important one of all containers.
	// +optional
	Verdict Verdict `json:"verdict,omitempty"`
	// daysObserved is the number of days with usage data, today excluded.
	// +optional
	DaysObserved int32 `json:"daysObserved"`
	// +optional
	CPU ResourceSummary `json:"cpu,omitzero"`
	// +optional
	Memory ResourceSummary `json:"memory,omitzero"`
	// +listType=atomic
	// +optional
	Containers []ContainerProfile `json:"containers,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=wp
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.verdict`
// +kubebuilder:printcolumn:name="CPU Req",type=string,JSONPath=`.status.cpu.request`
// +kubebuilder:printcolumn:name="CPU Peak",type=string,JSONPath=`.status.cpu.peak`
// +kubebuilder:printcolumn:name="CPU Suggested",type=string,JSONPath=`.status.cpu.suggested`
// +kubebuilder:printcolumn:name="Mem Req",type=string,JSONPath=`.status.memory.request`
// +kubebuilder:printcolumn:name="Mem Peak",type=string,JSONPath=`.status.memory.peak`
// +kubebuilder:printcolumn:name="Mem Suggested",type=string,JSONPath=`.status.memory.suggested`
// +kubebuilder:printcolumn:name="Days",type=integer,JSONPath=`.status.daysObserved`

// WorkloadProfile shows what the pods of one Deployment really use, compared with what
// its manifest asks for. The controller creates one for every Deployment it manages, with
// the same name, and it is deleted together with the Deployment.
type WorkloadProfile struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +optional
	Status WorkloadProfileStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// WorkloadProfileList contains a list of WorkloadProfile
type WorkloadProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []WorkloadProfile `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &WorkloadProfile{}, &WorkloadProfileList{})
		return nil
	})
}
