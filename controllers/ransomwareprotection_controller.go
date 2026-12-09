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

package controllers

import (
	"context"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	csiv1 "github.com/IBM/ibm-block-csi-operator/api/v1"
)

const (
	// RansomwareThreatAnnotation can be set on a RansomwareProtection CR by hand to contain the workloads without
	// waiting for the storage system (for example to rehearse the demo). The value is an RFC3339 time of
	// detection, or any other value for "now".
	RansomwareThreatAnnotation = "csi.ibm.com/threat-detected-at"

	// The array.csi.ibm.com/* annotations are written on the CR by the IBM block CSI driver controller. They carry
	// the Ransomware Threat Detection state of the storage system volume group that holds the protected volume.
	arrayAnnotationVolumeGroup            = "array.csi.ibm.com/volume-group"
	arrayAnnotationAnomalySequenceNumber  = "array.csi.ibm.com/anomaly-sequence-number"
	arrayAnnotationLastGoodSnapshot       = "array.csi.ibm.com/last-good-snapshot"
	arrayAnnotationLastGoodSnapshotHandle = "array.csi.ibm.com/last-good-snapshot-handle"
	arrayAnnotationAnomalyTriggeredSnap   = "array.csi.ibm.com/anomaly-triggered-snapshot"

	ransomwareLabel           = "csi.ibm.com/ransomware-protection"
	ransomwareQuarantineLabel = "csi.ibm.com/ransomware-quarantine"

	blockCSIDriverName = "block.csi.ibm.com"

	reconcilePeriod    = 30 * time.Second
	recoveryPollPeriod = 5 * time.Second
)

var (
	volumeSnapshotGVK        = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}
	volumeSnapshotContentGVK = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotContent"}

	ransomwareLog = logf.Log.WithName("ransomwareprotection_controller")
)

// RansomwareProtectionReconciler reconciles a RansomwareProtection object.
//
// The storage system does the detection (Ransomware Threat Detection) and keeps the last good snapshot. The IBM
// block CSI driver publishes that state as annotations on the resource. This reconciler:
//
//	Monitoring -> the array reports a threat -> Contained (workloads scaled to zero, PVC labeled)
//	Contained  -> recovery requested         -> Recovering (PVC created from the array's last good snapshot)
//	Recovering -> PVC bound                  -> Recovered
type RansomwareProtectionReconciler struct {
	client.Client
	// APIReader reads without the cache. It is required because the manager cache is limited to the operator
	// namespace, while the protected PVC lives in another namespace.
	APIReader client.Reader
	Scheme    *runtime.Scheme
}

// +kubebuilder:rbac:groups=csi.ibm.com,resources=ransomwareprotections;ransomwareprotections/status;ransomwareprotections/finalizers,verbs=*
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;create
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotcontents,verbs=get;list;create
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;create;update;patch
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets,verbs=get;list;update;patch

func (r *RansomwareProtectionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reqLogger := ransomwareLog.WithValues("Request.Namespace", req.Namespace, "Request.Name", req.Name)

	rp := &csiv1.RansomwareProtection{}
	if err := r.Get(ctx, req.NamespacedName, rp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !rp.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	var (
		res ctrl.Result
		err error
	)
	switch rp.Status.Phase {
	case csiv1.RansomwarePhaseContained:
		res, err = r.reconcileContained(ctx, rp)
	case csiv1.RansomwarePhaseRecovering:
		res, err = r.reconcileRecovering(ctx, rp)
	case csiv1.RansomwarePhaseRecovered:
		res, err = r.reconcileRecovered(ctx, rp)
	default:
		res, err = r.reconcileMonitoring(ctx, rp)
	}
	if err != nil {
		reqLogger.Error(err, "reconcile failed", "phase", rp.Status.Phase)
		return r.setMessage(ctx, rp, err.Error(), err)
	}
	return res, nil
}

func (r *RansomwareProtectionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&csiv1.RansomwareProtection{}).
		Complete(r)
}

// ---- Monitoring ----------------------------------------------------------------------------------------------

func (r *RansomwareProtectionReconciler) reconcileMonitoring(ctx context.Context, rp *csiv1.RansomwareProtection) (ctrl.Result, error) {
	changed := syncArrayState(rp)

	manualAt, manual := manualThreatDetectedAt(rp)
	if rp.Status.AnomalySequenceNumber != "" || manual {
		return r.contain(ctx, rp, manualAt)
	}

	if rp.Status.Phase != csiv1.RansomwarePhaseMonitoring {
		rp.Status.Phase = csiv1.RansomwarePhaseMonitoring
		rp.Status.Message = ""
		changed = true
	}
	if changed {
		if err := r.Status().Update(ctx, rp); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: reconcilePeriod}, nil
}

// syncArrayState copies the storage system state that the CSI driver published in the annotations to status. It
// reports whether status changed. Outside of the Monitoring phase an empty annotation never erases what was
// recorded, so the last good snapshot survives the storage system clearing the event.
func syncArrayState(rp *csiv1.RansomwareProtection) bool {
	monitoring := rp.Status.Phase == "" || rp.Status.Phase == csiv1.RansomwarePhaseMonitoring
	changed := false
	set := func(field *string, annotation string, clearable bool) {
		value := rp.Annotations[annotation]
		if (value == "" && !clearable) || *field == value {
			return
		}
		*field = value
		changed = true
	}
	set(&rp.Status.VolumeGroup, arrayAnnotationVolumeGroup, false)
	set(&rp.Status.AnomalySequenceNumber, arrayAnnotationAnomalySequenceNumber, monitoring)
	set(&rp.Status.LastGoodSnapshot, arrayAnnotationLastGoodSnapshot, monitoring)
	set(&rp.Status.LastGoodSnapshotHandle, arrayAnnotationLastGoodSnapshotHandle, monitoring)
	set(&rp.Status.AnomalyTriggeredSnapshot, arrayAnnotationAnomalyTriggeredSnap, monitoring)
	return changed
}

// ---- Containment ---------------------------------------------------------------------------------------------

func (r *RansomwareProtectionReconciler) contain(ctx context.Context, rp *csiv1.RansomwareProtection, threatAt time.Time) (ctrl.Result, error) {
	workloads, err := r.findWorkloads(ctx, rp)
	if err != nil {
		return ctrl.Result{}, err
	}

	detected := metav1.NewTime(threatAt)
	rp.Status.Phase = csiv1.RansomwarePhaseContained
	rp.Status.ThreatDetectedAt = &detected
	rp.Status.ScaledWorkloads = workloads
	rp.Status.Message = containedMessage(rp)
	// Persist what is about to be scaled down before touching the workloads, so replicas are never lost.
	if err := r.Status().Update(ctx, rp); err != nil {
		return ctrl.Result{}, err
	}
	ransomwareLog.Info("threat contained", "pvc", rp.Spec.PVCName, "volumeGroup", rp.Status.VolumeGroup,
		"anomaly", rp.Status.AnomalySequenceNumber, "lastGoodSnapshot", rp.Status.LastGoodSnapshot)
	return r.reconcileContained(ctx, rp)
}

func containedMessage(rp *csiv1.RansomwareProtection) string {
	if rp.Status.LastGoodSnapshotHandle == "" {
		return "threat reported; workloads stopped, but the storage system reports no last good snapshot yet"
	}
	return fmt.Sprintf("threat reported; workloads stopped, last good snapshot is %s, waiting for recovery request",
		rp.Status.LastGoodSnapshot)
}

func (r *RansomwareProtectionReconciler) reconcileContained(ctx context.Context, rp *csiv1.RansomwareProtection) (ctrl.Result, error) {
	if syncArrayState(rp) {
		rp.Status.Message = containedMessage(rp)
		if err := r.Status().Update(ctx, rp); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.labelPVC(ctx, rp, rp.Spec.PVCName, ransomwareQuarantineLabel, "true"); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.scaleWorkloads(ctx, rp, false); err != nil {
		return ctrl.Result{}, err
	}
	if rp.Spec.Recovery.Requested && rp.Status.LastGoodSnapshotHandle != "" {
		return r.startRecovery(ctx, rp)
	}
	return ctrl.Result{RequeueAfter: reconcilePeriod}, nil
}

// findWorkloads returns the Deployments and StatefulSets in the target namespace that use the protected PVC.
func (r *RansomwareProtectionReconciler) findWorkloads(ctx context.Context, rp *csiv1.RansomwareProtection) ([]csiv1.ScaledWorkload, error) {
	var result []csiv1.ScaledWorkload
	ns, pvc := rp.Spec.TargetNamespace, rp.Spec.PVCName

	deployments := &appsv1.DeploymentList{}
	if err := r.APIReader.List(ctx, deployments, client.InNamespace(ns)); err != nil {
		return nil, fmt.Errorf("failed to list Deployments: %w", err)
	}
	for _, d := range deployments.Items {
		if podSpecUsesPVC(&d.Spec.Template.Spec, pvc) && replicasOf(d.Spec.Replicas) > 0 {
			result = append(result, csiv1.ScaledWorkload{Kind: "Deployment", Name: d.Name, Replicas: replicasOf(d.Spec.Replicas)})
		}
	}

	statefulSets := &appsv1.StatefulSetList{}
	if err := r.APIReader.List(ctx, statefulSets, client.InNamespace(ns)); err != nil {
		return nil, fmt.Errorf("failed to list StatefulSets: %w", err)
	}
	for _, s := range statefulSets.Items {
		if (podSpecUsesPVC(&s.Spec.Template.Spec, pvc) || statefulSetOwnsPVC(&s, pvc)) && replicasOf(s.Spec.Replicas) > 0 {
			result = append(result, csiv1.ScaledWorkload{Kind: "StatefulSet", Name: s.Name, Replicas: replicasOf(s.Spec.Replicas)})
		}
	}
	return result, nil
}

// scaleWorkloads scales the workloads recorded in status to zero (down) or back to their recorded replicas (up).
func (r *RansomwareProtectionReconciler) scaleWorkloads(ctx context.Context, rp *csiv1.RansomwareProtection, up bool) error {
	for _, w := range rp.Status.ScaledWorkloads {
		target := int32(0)
		if up {
			target = w.Replicas
		}
		key := types.NamespacedName{Namespace: rp.Spec.TargetNamespace, Name: w.Name}
		var obj client.Object
		var replicas **int32
		switch w.Kind {
		case "Deployment":
			d := &appsv1.Deployment{}
			obj, replicas = d, &d.Spec.Replicas
		case "StatefulSet":
			s := &appsv1.StatefulSet{}
			obj, replicas = s, &s.Spec.Replicas
		default:
			continue
		}
		if err := r.APIReader.Get(ctx, key, obj); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if replicasOf(*replicas) == target {
			continue
		}
		*replicas = &target
		if err := r.Update(ctx, obj); err != nil {
			return fmt.Errorf("failed to scale %s %s: %w", w.Kind, w.Name, err)
		}
		ransomwareLog.Info("scaled workload", "kind", w.Kind, "name", w.Name, "replicas", target)
	}
	return nil
}

// ---- Recovery ------------------------------------------------------------------------------------------------

func restoreSnapshotName(rp *csiv1.RansomwareProtection) string {
	return rp.Spec.PVCName + "-last-good"
}

func restoreSnapshotContentName(rp *csiv1.RansomwareProtection) string {
	return "ransomware-restore-" + string(rp.UID)
}

// ensureRestoreSnapshot makes the storage system's last good snapshot visible to Kubernetes. That snapshot was
// created on the storage system (by its schedule), so it has no VolumeSnapshot. A pre-provisioned
// VolumeSnapshotContent pointing at the snapshot handle, bound to a VolumeSnapshot, lets a PVC use it as dataSource.
// The deletionPolicy is Retain: deleting the Kubernetes objects never deletes the snapshot on the storage system.
func (r *RansomwareProtectionReconciler) ensureRestoreSnapshot(ctx context.Context, rp *csiv1.RansomwareProtection) error {
	snapshotName := restoreSnapshotName(rp)
	contentName := restoreSnapshotContentName(rp)

	content := &unstructured.Unstructured{}
	content.SetGroupVersionKind(volumeSnapshotContentGVK)
	content.SetName(contentName)
	content.SetLabels(map[string]string{ransomwareLabel: rp.Name})
	content.Object["spec"] = map[string]interface{}{
		"deletionPolicy": "Retain",
		"driver":         blockCSIDriverName,
		"source":         map[string]interface{}{"snapshotHandle": rp.Status.LastGoodSnapshotHandle},
		"volumeSnapshotRef": map[string]interface{}{
			"name":      snapshotName,
			"namespace": rp.Spec.TargetNamespace,
		},
	}
	if err := r.Create(ctx, content); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create VolumeSnapshotContent: %w", err)
	}

	snapshot := &unstructured.Unstructured{}
	snapshot.SetGroupVersionKind(volumeSnapshotGVK)
	snapshot.SetName(snapshotName)
	snapshot.SetNamespace(rp.Spec.TargetNamespace)
	snapshot.SetLabels(map[string]string{ransomwareLabel: rp.Name})
	snapshot.Object["spec"] = map[string]interface{}{
		"source": map[string]interface{}{"volumeSnapshotContentName": contentName},
	}
	if err := r.Create(ctx, snapshot); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create VolumeSnapshot: %w", err)
	}
	return nil
}

func (r *RansomwareProtectionReconciler) startRecovery(ctx context.Context, rp *csiv1.RansomwareProtection) (ctrl.Result, error) {
	original := &corev1.PersistentVolumeClaim{}
	key := types.NamespacedName{Namespace: rp.Spec.TargetNamespace, Name: rp.Spec.PVCName}
	if err := r.APIReader.Get(ctx, key, original); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to read protected PVC (needed for size and StorageClass): %w", err)
	}

	// The clock starts before the snapshot is exposed, so the measured time covers the whole recovery.
	started := metav1.Now()
	if err := r.ensureRestoreSnapshot(ctx, rp); err != nil {
		return ctrl.Result{}, err
	}

	restoredName := rp.Spec.Recovery.RestoredPVCName
	if restoredName == "" {
		restoredName = rp.Spec.PVCName + "-restored"
	}
	apiGroup := volumeSnapshotGVK.Group
	restored := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      restoredName,
			Namespace: rp.Spec.TargetNamespace,
			Labels:    map[string]string{ransomwareLabel: rp.Name},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      original.Spec.AccessModes,
			StorageClassName: original.Spec.StorageClassName,
			VolumeMode:       original.Spec.VolumeMode,
			Resources: corev1.VolumeResourceRequirements{
				Requests: original.Spec.Resources.Requests,
			},
			DataSource: &corev1.TypedLocalObjectReference{
				APIGroup: &apiGroup,
				Kind:     volumeSnapshotGVK.Kind,
				Name:     restoreSnapshotName(rp),
			},
		},
	}
	if err := r.Create(ctx, restored); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, fmt.Errorf("failed to create restored PVC: %w", err)
	}

	rp.Status.Phase = csiv1.RansomwarePhaseRecovering
	rp.Status.RestoredPVC = restoredName
	rp.Status.RecoveryStartedAt = &started
	rp.Status.Message = fmt.Sprintf("restoring %s from the storage system snapshot %s", restoredName, rp.Status.LastGoodSnapshot)
	if err := r.Status().Update(ctx, rp); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: recoveryPollPeriod}, nil
}

func (r *RansomwareProtectionReconciler) reconcileRecovering(ctx context.Context, rp *csiv1.RansomwareProtection) (ctrl.Result, error) {
	restored := &corev1.PersistentVolumeClaim{}
	key := types.NamespacedName{Namespace: rp.Spec.TargetNamespace, Name: rp.Status.RestoredPVC}
	if err := r.APIReader.Get(ctx, key, restored); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to read restored PVC: %w", err)
	}
	if restored.Status.Phase != corev1.ClaimBound {
		// A StorageClass with volumeBindingMode WaitForFirstConsumer binds only once a pod uses the PVC.
		return ctrl.Result{RequeueAfter: recoveryPollPeriod}, nil
	}

	done := metav1.Now()
	rp.Status.Phase = csiv1.RansomwarePhaseRecovered
	rp.Status.RecoveryCompletedAt = &done
	if rp.Status.RecoveryStartedAt != nil {
		rp.Status.RecoverySeconds = int64(done.Sub(rp.Status.RecoveryStartedAt.Time).Seconds())
	}
	rp.Status.Message = fmt.Sprintf("PVC %s restored; point the workloads at it, then set recovery.resumeWorkloads",
		rp.Status.RestoredPVC)
	if err := r.Status().Update(ctx, rp); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *RansomwareProtectionReconciler) reconcileRecovered(ctx context.Context, rp *csiv1.RansomwareProtection) (ctrl.Result, error) {
	if !rp.Spec.Recovery.ResumeWorkloads || len(rp.Status.ScaledWorkloads) == 0 {
		return ctrl.Result{}, nil
	}
	if err := r.scaleWorkloads(ctx, rp, true); err != nil {
		return ctrl.Result{}, err
	}
	rp.Status.ScaledWorkloads = nil
	rp.Status.Message = "workloads resumed"
	return ctrl.Result{}, r.Status().Update(ctx, rp)
}

// ---- Helpers -------------------------------------------------------------------------------------------------

func (r *RansomwareProtectionReconciler) setMessage(ctx context.Context, rp *csiv1.RansomwareProtection, msg string, cause error) (ctrl.Result, error) {
	if rp.Status.Message != msg {
		rp.Status.Message = msg
		if err := r.Status().Update(ctx, rp); err != nil {
			ransomwareLog.Error(err, "failed to update status message")
		}
	}
	return ctrl.Result{}, cause
}

func (r *RansomwareProtectionReconciler) labelPVC(ctx context.Context, rp *csiv1.RansomwareProtection, name, label, value string) error {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: rp.Spec.TargetNamespace, Name: name}, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if pvc.Labels[label] == value {
		return nil
	}
	patch := client.MergeFrom(pvc.DeepCopy())
	if pvc.Labels == nil {
		pvc.Labels = map[string]string{}
	}
	pvc.Labels[label] = value
	return r.Patch(ctx, pvc, patch)
}

// manualThreatDetectedAt reports a threat that was set by hand with RansomwareThreatAnnotation.
func manualThreatDetectedAt(rp *csiv1.RansomwareProtection) (time.Time, bool) {
	value, found := rp.Annotations[RansomwareThreatAnnotation]
	if !found || value == "" {
		return time.Now(), false
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t, true
	}
	return time.Now(), true
}

func podSpecUsesPVC(spec *corev1.PodSpec, pvc string) bool {
	for _, v := range spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == pvc {
			return true
		}
	}
	return false
}

// statefulSetOwnsPVC matches PVCs generated from volumeClaimTemplates, named <template>-<statefulset>-<ordinal>.
func statefulSetOwnsPVC(s *appsv1.StatefulSet, pvc string) bool {
	for _, t := range s.Spec.VolumeClaimTemplates {
		if strings.HasPrefix(pvc, t.Name+"-"+s.Name+"-") {
			return true
		}
	}
	return false
}

func replicasOf(r *int32) int32 {
	if r == nil {
		return 1
	}
	return *r
}
