/*
Copyright 2026 The RBG Authors.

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

package reconciler

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
)

func ConstructRoleStatue(rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec, currentReplicas, currentReady, updatedReplicas int32) workloadsv1alpha2.RoleStatus {
	status, found := rbg.GetRoleStatus(role.Name)
	if !found || status.Replicas != currentReplicas ||
		status.ReadyReplicas != currentReady ||
		status.UpdatedReplicas != updatedReplicas {
		status = workloadsv1alpha2.RoleStatus{
			Name:            role.Name,
			Replicas:        currentReplicas,
			ReadyReplicas:   currentReady,
			UpdatedReplicas: updatedReplicas,
		}
	}
	return status
}

// ConstructWorkloadRoleStatus handles the common pattern of constructing a role status
// from a workload that may not have observed the latest generation yet. If the
// workload's controller hasn't observed the latest generation, it returns an empty
// status (don't treat this as an error, otherwise constructAndUpdateRoleStatuses
// would bail out before calling updateRBGStatus). Otherwise it delegates to
// ConstructRoleStatue.
func ConstructWorkloadRoleStatus(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	replicas, readyReplicas, updatedReplicas int32,
	generation, observedGeneration int64,
) workloadsv1alpha2.RoleStatus {
	if observedGeneration < generation {
		// Don't return a zeroed RoleStatus here: doing so would overwrite the
		// previously recorded replicas/readyReplicas with zeros in updateRBGStatus,
		// causing transient but incorrect status flickering. Instead, return the
		// last known status from RBG to preserve the current observed state.
		logger := log.FromContext(ctx)
		logger.V(1).Info("workload status not yet observed, preserving last known status for this role",
			"role", role.Name,
			"generation", generation,
			"observedGeneration", observedGeneration,
		)
		if status, found := rbg.GetRoleStatus(role.Name); found {
			return status
		}
		return workloadsv1alpha2.RoleStatus{Name: role.Name}
	}
	return ConstructRoleStatue(rbg, role, replicas, readyReplicas, updatedReplicas)
}

// CleanupOrphanedObjs deletes the objects of gvk that the RoleBasedGroup controls but no role
// claims. reader serves the headless Service reads that decide whether a deletion must wait for
// the Service handoff (see deferForHeadlessServiceHandoff); pass an uncached reader so a Service
// re-pointed earlier in the same reconcile pass is seen. A nil reader falls back to c.
func CleanupOrphanedObjs(
	ctx context.Context, c client.Client, reader client.Reader,
	rbg *workloadsv1alpha2.RoleBasedGroup, gvk schema.GroupVersionKind,
) error {
	logger := log.FromContext(ctx)
	if reader == nil {
		reader = c
	}

	objList := &unstructured.UnstructuredList{}
	objList.SetGroupVersionKind(gvk)
	// list obj managed by rbg
	if err := c.List(
		ctx, objList, client.InNamespace(rbg.Namespace),
		client.MatchingLabels(
			map[string]string{
				constants.GroupNameLabelKey: rbg.Name,
			},
		),
	); err != nil {
		return err
	}

	for _, obj := range objList.Items {
		if !v1.IsControlledBy(&obj, rbg) {
			continue
		}
		found := false
		for _, role := range rbg.Spec.Roles {
			if role.GetWorkloadSpec().Kind == obj.GetObjectKind().GroupVersionKind().Kind && rbg.GetWorkloadName(&role) == obj.GetName() {
				found = true
				break
			}
		}
		if !found {
			deferred, err := deferForHeadlessServiceHandoff(ctx, reader, rbg, &obj)
			if err != nil {
				return err
			}
			if deferred {
				logger.Info("defer deleting old-kind workload until its headless service names the new workload",
					"gvk", obj.GetObjectKind().GroupVersionKind().String(),
					"namespace", obj.GetNamespace(),
					"obj", obj.GetName())
				continue
			}
			if err := c.Delete(ctx, &obj); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete obj %s error: %s", obj.GetName(), err.Error())
			}
			// The deletion of headless services depends on its own reference
			logger.Info("delete obj",
				"gvk", obj.GetObjectKind().GroupVersionKind().String(),
				"namespace", obj.GetNamespace(),
				"obj", obj.GetName())
		}
	}

	return nil
}

// headlessServiceWorkloadKinds are the workload kinds whose reconcilers apply the role's headless
// Service (see StatefulSetReconciler and RoleInstanceSetReconciler).
var headlessServiceWorkloadKinds = map[string]bool{
	"StatefulSet":     true,
	"RoleInstanceSet": true,
}

// deferForHeadlessServiceHandoff reports whether deleting obj, a workload no role claims under
// its kind, must wait because a role still uses the same workload name under another kind that
// reconciles a headless Service, and that role's Service is still owned only by obj. Deleting obj
// then would garbage collect the Service; for a legacy Service named after the workload, the
// recreated Service would also move to the s-prefixed name.
//
// The Service is read through reader, which must be uncached: the role's workload reconcile
// re-points the Service with server-side apply earlier in the same pass, and the informer cache
// usually still shows the old owner set at this point. The Service's owner is the workload, not
// the RoleBasedGroup, so its update does not requeue the group; an uncached read lets the
// deletion happen in the pass that re-pointed the Service. The deferral then only holds on a pass
// where the role's reconcile did not reach the Service apply, and every such pass returns an
// error from the role reconcile (failed workload or Service apply, unmet dependencies), so the
// group is requeued with backoff until the handoff completes.
func deferForHeadlessServiceHandoff(
	ctx context.Context, reader client.Reader, rbg *workloadsv1alpha2.RoleBasedGroup, obj *unstructured.Unstructured,
) (bool, error) {
	var role *workloadsv1alpha2.RoleSpec
	for i := range rbg.Spec.Roles {
		r := &rbg.Spec.Roles[i]
		if rbg.GetWorkloadName(r) == obj.GetName() && headlessServiceWorkloadKinds[r.GetWorkloadSpec().Kind] {
			role = r
			break
		}
	}
	if role == nil {
		return false, nil
	}
	names := []string{rbg.GetWorkloadName(role)}
	if svcName := rbg.GetServiceName(role); svcName != names[0] {
		names = append(names, svcName)
	}
	for _, name := range names {
		svc := &corev1.Service{}
		if err := reader.Get(ctx, types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}, svc); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return false, fmt.Errorf("get headless service %s error: %w", name, err)
		}
		if ownedOnlyBy(svc.OwnerReferences, obj.GetUID()) {
			return true, nil
		}
	}
	return false, nil
}

// ownedOnlyBy reports whether every owner reference names uid, so deleting that owner lets the
// garbage collector delete the dependent.
func ownedOnlyBy(refs []v1.OwnerReference, uid types.UID) bool {
	if len(refs) == 0 {
		return false
	}
	for _, ref := range refs {
		if ref.UID != uid {
			return false
		}
	}
	return true
}

// ErrWorkloadNotClaimable reports that a role's workload exists under its name but the
// RoleBasedGroup may not manage it.
var ErrWorkloadNotClaimable = errors.New("workload is not claimable by this RoleBasedGroup")

// checkWorkloadClaimable rejects only a workload the current rbg genuinely may not manage: one
// controlled by a different RoleBasedGroup (foreign uid, e.g. left by a same-named RBG deleted in
// the background), or an orphan that does not carry this group's label. An orphaned workload that
// still carries the group's label (e.g. left by kubectl delete --cascade=orphan) is claimable: the
// apply that follows re-attaches the controller reference, adopting it.
//
// A terminating workload the rbg itself owns must stay claimable: rejecting it would abort the role
// reconcile with an error, which propagates out of reconcileRoles and skips the cleanup step, so a
// role removed from the spec would keep its leftover workload and dependents running.
func checkWorkloadClaimable(obj v1.Object, rbg *workloadsv1alpha2.RoleBasedGroup) error {
	ref := v1.GetControllerOfNoCopy(obj)
	switch {
	case ref == nil:
		if obj.GetLabels()[constants.GroupNameLabelKey] != rbg.Name {
			return fmt.Errorf(
				"%w: %s has no controller reference and does not carry %s=%s",
				ErrWorkloadNotClaimable, obj.GetName(), constants.GroupNameLabelKey, rbg.Name,
			)
		}
	case ref.UID != rbg.UID:
		return fmt.Errorf("%w: %s is controlled by uid %s", ErrWorkloadNotClaimable, obj.GetName(), ref.UID)
	}
	return nil
}

func RecreateObj(ctx context.Context, c client.Client, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec, gvk schema.GroupVersionKind) error {
	logger := log.FromContext(ctx)
	if rbg == nil || role == nil {
		return nil
	}

	objName := rbg.GetWorkloadName(role)
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)

	err := c.Get(ctx, types.NamespacedName{Name: objName, Namespace: rbg.Namespace}, obj)
	// if obj is not found, skip delete obj
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	logger.Info(fmt.Sprintf("Recreate obj workload, delete obj kind: %s, namespace: %s, name: %s", gvk.Kind, rbg.Namespace, objName))
	if err := c.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	// wait new obj create
	var retErr error
	err = wait.PollUntilContextTimeout(
		ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			newObj := &unstructured.Unstructured{}
			newObj.SetGroupVersionKind(gvk)
			retErr = c.Get(ctx, types.NamespacedName{Name: objName, Namespace: rbg.Namespace}, newObj)
			if retErr != nil {
				if apierrors.IsNotFound(retErr) {
					return false, nil
				}
				return false, retErr
			}
			return true, nil
		},
	)

	if err != nil {
		logger.Error(retErr, "wait new obj creating error")
		return retErr
	}

	return nil
}

// checkWorkloadReady returns true when readyReplicas matches desiredReplicas, or
// when the workload is mid-rolling-update (inRollout), its role participates in
// a CoordinatedPolicy maxSkew rule, and at least one replica is still ready
// (readyReplicas > 0). CoordinatedPolicy is only read when inRollout is true,
// avoiding lookups on steady-state, initial-creation, and pure scale-up paths.
func checkWorkloadReady(
	ctx context.Context,
	reader client.Reader,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleName string,
	inRollout bool,
	readyReplicas int32,
	desiredReplicas *int32,
) (bool, error) {
	if inRollout {
		inMaxSkew, err := utils.RoleInMaxSkewCoordinationV2WithClient(ctx, reader, rbg, roleName)
		if err != nil {
			return false, err
		}
		if inMaxSkew {
			return readyReplicas > 0, nil
		}
	}
	return readyReplicas == ptr.Deref(desiredReplicas, 1), nil
}
