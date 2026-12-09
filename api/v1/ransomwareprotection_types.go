/**
 * Copyright 2026 IBM Corp.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RansomwarePhase is the lifecycle phase of a RansomwareProtection.
type RansomwarePhase string

const (
	// RansomwarePhaseMonitoring means the storage system is watched for a ransomware threat.
	RansomwarePhaseMonitoring RansomwarePhase = "Monitoring"
	// RansomwarePhaseContained means the storage system reported a threat and the workloads are stopped.
	RansomwarePhaseContained RansomwarePhase = "Contained"
	// RansomwarePhaseRecovering means a PVC is being restored from the storage system's last good snapshot.
	RansomwarePhaseRecovering RansomwarePhase = "Recovering"
	// RansomwarePhaseRecovered means the restored PVC is bound and ready to be used.
	RansomwarePhaseRecovered RansomwarePhase = "Recovered"
)

// SecretReference points to the IBM block CSI array secret.
type SecretReference struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// ArrayProtectionSpec optionally configures the storage system's Ransomware Threat Detection settings
// (chanomalydetection). These settings are system wide, and are changed only when they are set here.
type ArrayProtectionSpec struct {
	// AnomalySnapshot makes the storage system trigger a volume group snapshot when a threat is detected.
	// +kubebuilder:validation:Optional
	AnomalySnapshot *bool `json:"anomalySnapshot,omitempty"`

	// AnomalySnapshotRetentionDays is the retention of the snapshot triggered on a threat.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=365
	AnomalySnapshotRetentionDays *int32 `json:"anomalySnapshotRetentionDays,omitempty"`

	// LatestSnapshotExtensionDays extends the retention of the last good snapshot when a threat is detected.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=365
	LatestSnapshotExtensionDays *int32 `json:"latestSnapshotExtensionDays,omitempty"`
}

// RansomwareRecoverySpec drives recovery after containment.
type RansomwareRecoverySpec struct {
	// Requested starts recovery. It is honored only in the Contained phase.
	// +kubebuilder:validation:Optional
	Requested bool `json:"requested,omitempty"`

	// RestoredPVCName is the name of the PVC created from the last good snapshot.
	// Defaults to "<pvcName>-restored".
	// +kubebuilder:validation:Optional
	RestoredPVCName string `json:"restoredPVCName,omitempty"`

	// ResumeWorkloads scales workloads stopped by containment back to their original replicas.
	// Set it after the workloads were pointed at the restored PVC.
	// +kubebuilder:validation:Optional
	ResumeWorkloads bool `json:"resumeWorkloads,omitempty"`
}

// RansomwareProtectionSpec defines the desired state of RansomwareProtection.
//
// Detection, the last good ("golden") snapshot and the automatic snapshot are features of the storage system
// (Ransomware Threat Detection). The IBM block CSI driver reads that state and publishes it on this resource; the
// operator contains the workloads and recovers from the storage system's last good snapshot.
type RansomwareProtectionSpec struct {
	// TargetNamespace is the namespace of the protected PVC.
	TargetNamespace string `json:"targetNamespace"`

	// PVCName is the protected PersistentVolumeClaim. Its volume must be in a volume group on the storage system.
	PVCName string `json:"pvcName"`

	// ArraySecret is the IBM block CSI array secret used to read the storage system's ransomware state.
	ArraySecret SecretReference `json:"arraySecret"`

	// ArrayProtection optionally configures the storage system's ransomware threat detection settings.
	// +kubebuilder:validation:Optional
	ArrayProtection *ArrayProtectionSpec `json:"arrayProtection,omitempty"`

	// Recovery drives the recovery workflow.
	// +kubebuilder:validation:Optional
	Recovery RansomwareRecoverySpec `json:"recovery,omitempty"`
}

// ScaledWorkload records a workload that containment scaled to zero.
type ScaledWorkload struct {
	// Kind is Deployment or StatefulSet.
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Replicas is the replica count before containment.
	Replicas int32 `json:"replicas"`
}

// RansomwareProtectionStatus defines the observed state of RansomwareProtection
type RansomwareProtectionStatus struct {
	Phase RansomwarePhase `json:"phase,omitempty"`

	// VolumeGroup is the storage system volume group that holds the protected volume.
	VolumeGroup string `json:"volumeGroup,omitempty"`

	// AnomalySequenceNumber is the event sequence number of the storage system's unfixed ransomware threat event.
	AnomalySequenceNumber string `json:"anomalySequenceNumber,omitempty"`

	// LastGoodSnapshot is the volume group snapshot the storage system marked retention_extended, the last
	// snapshot before the threat. LastGoodSnapshotHandle is its CSI snapshot handle for the protected volume.
	LastGoodSnapshot       string `json:"lastGoodSnapshot,omitempty"`
	LastGoodSnapshotHandle string `json:"lastGoodSnapshotHandle,omitempty"`

	// AnomalyTriggeredSnapshot is the snapshot the storage system triggered by itself when it detected the threat.
	AnomalyTriggeredSnapshot string `json:"anomalyTriggeredSnapshot,omitempty"`

	ThreatDetectedAt *metav1.Time     `json:"threatDetectedAt,omitempty"`
	ScaledWorkloads  []ScaledWorkload `json:"scaledWorkloads,omitempty"`

	RestoredPVC         string       `json:"restoredPVC,omitempty"`
	RecoveryStartedAt   *metav1.Time `json:"recoveryStartedAt,omitempty"`
	RecoveryCompletedAt *metav1.Time `json:"recoveryCompletedAt,omitempty"`
	// RecoverySeconds is the time from recovery start until the restored PVC was bound.
	RecoverySeconds int64 `json:"recoverySeconds,omitempty"`

	Message string `json:"message,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:printcolumn:name="PVC",type=string,JSONPath=`.spec.pvcName`
//+kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
//+kubebuilder:printcolumn:name="VolumeGroup",type=string,JSONPath=`.status.volumeGroup`
//+kubebuilder:printcolumn:name="Anomaly",type=string,JSONPath=`.status.anomalySequenceNumber`
//+kubebuilder:printcolumn:name="LastGoodSnapshot",type=string,JSONPath=`.status.lastGoodSnapshot`
//+kubebuilder:printcolumn:name="RecoverySeconds",type=integer,JSONPath=`.status.recoverySeconds`

// RansomwareProtection is the Schema for the ransomwareprotections API
type RansomwareProtection struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RansomwareProtectionSpec   `json:"spec,omitempty"`
	Status RansomwareProtectionStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// RansomwareProtectionList contains a list of RansomwareProtection
type RansomwareProtectionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RansomwareProtection `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RansomwareProtection{}, &RansomwareProtectionList{})
}
