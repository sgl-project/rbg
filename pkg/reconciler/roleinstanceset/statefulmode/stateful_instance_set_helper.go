/*
Copyright 2026 The RBG Authors.
Copyright 2019 The Kruise Authors.
Copyright 2016 The Kubernetes Authors.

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

package statefulmode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	intstrutil "k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/controller/history"
	"k8s.io/utils/lru"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instanceinplace "sigs.k8s.io/rbgs/pkg/inplace/instance/inplaceupdate"
	instancepolicy "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/instancepolicy"
)

var patchCodec = scheme.Codecs.LegacyCodec(workloadsv1alpha2.SchemeGroupVersion)

// nextRevision finds the next valid revision number based on revisions
func nextRevision(revisions []*apps.ControllerRevision) int64 {
	count := len(revisions)
	if count <= 0 {
		return 1
	}
	return revisions[count-1].Revision + 1
}

// newRevision creates a new ControllerRevision containing a patch that reapplies the target state of set
func newRevision(set *workloadsv1alpha2.RoleInstanceSet, revision int64, collisionCount *int32) (*apps.ControllerRevision, error) {
	patch, err := getPatch(set)
	if err != nil {
		return nil, err
	}
	var matchLabels map[string]string
	if set.Spec.Selector != nil {
		matchLabels = set.Spec.Selector.MatchLabels
	}
	cr, err := history.NewControllerRevision(set,
		controllerKind,
		matchLabels,
		runtime.RawExtension{Raw: patch},
		revision,
		collisionCount)
	if err != nil {
		return nil, err
	}
	if cr.Annotations == nil {
		cr.Annotations = make(map[string]string)
	}
	for key, value := range set.Annotations {
		if key == constants.CommittedSkipOrdinalsAnnotationKey || key == constants.ExcludedOrdinalsAnnotationKey {
			continue
		}
		cr.Annotations[key] = value
	}
	return cr, nil
}

// getPatch returns a strategic merge patch that can be applied to restore a InstanceSet to a
// previous version. If the returned error is nil the patch is valid.
func getPatch(set *workloadsv1alpha2.RoleInstanceSet) ([]byte, error) {
	str, err := runtime.Encode(patchCodec, set)
	if err != nil {
		return nil, err
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(str, &raw); err != nil {
		return nil, err
	}
	objCopy := make(map[string]interface{})
	specCopy := make(map[string]interface{})

	// Check if spec exists and is a map
	specInterface, ok := raw["spec"]
	if !ok || specInterface == nil {
		return nil, fmt.Errorf("spec field is missing or nil in InstanceSet")
	}
	spec, ok := specInterface.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("spec field is not a map[string]interface{}")
	}

	// Check if roleInstanceTemplate exists and is a map
	templateInterface, ok := spec["roleInstanceTemplate"]
	if !ok || templateInterface == nil {
		return nil, fmt.Errorf("instanceTemplate field is missing or nil in InstanceSet spec")
	}
	template, ok := templateInterface.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("instanceTemplate field is not a map[string]interface{}")
	}

	instancepolicy.StripTemplateUpdatePolicy(template)
	delete(template, "lifecycle")
	specCopy["roleInstanceTemplate"] = template
	template["$patch"] = "replace"
	objCopy["spec"] = specCopy
	patch, err := json.Marshal(objCopy)
	return patch, err
}

// ApplyRevision returns a new InstanceSet constructed by applying the given revision to a clone of set
func ApplyRevision(set *workloadsv1alpha2.RoleInstanceSet, revision *apps.ControllerRevision) (*workloadsv1alpha2.RoleInstanceSet, error) {
	clone := set.DeepCopy()
	patched, err := strategicpatch.StrategicMergePatch([]byte(runtime.EncodeOrDie(patchCodec, clone)), revision.Data.Raw, clone)
	if err != nil {
		return nil, err
	}
	restoredSet := &workloadsv1alpha2.RoleInstanceSet{}
	err = json.Unmarshal(patched, restoredSet)
	if err != nil {
		return nil, err
	}
	// KEP-527 lifecycle snapshots are controller-propagated metadata, not rollout
	// inputs. Revisions intentionally omit them, so restore the live snapshot.
	restoredSet.Spec.RoleInstanceTemplate.Lifecycle = set.Spec.RoleInstanceTemplate.Lifecycle.DeepCopy()
	return restoredSet, nil
}

// revisionEqualityCacheKey uniquely identifies a semantic equality result by
// combining the RoleInstanceSet UID, its generation, and the ResourceVersion
// of the existing ControllerRevision being compared.
type revisionEqualityCacheKey struct {
	setUID                  types.UID
	setGeneration           int64
	revisionResourceVersion string
}

// SetMatchesRevision returns true if the proposedRevision (generated from the
// current set spec) semantically matches the existingRevision, even when their
// raw bytes differ due to serialization changes across client-go versions.
// It works by applying the existing revision back to the set, re-generating a
// patch with the current serialization format, and comparing the raw bytes.
// Results are cached in the provided LRU cache to avoid expensive
// reconstruction on every reconcile.
func SetMatchesRevision(
	set *workloadsv1alpha2.RoleInstanceSet,
	proposedRevision *apps.ControllerRevision,
	existingRevision *apps.ControllerRevision,
	cache *lru.Cache,
) bool {
	if existingRevision == nil || proposedRevision == nil || cache == nil {
		return false
	}
	cacheKey := revisionEqualityCacheKey{
		setUID:                  set.UID,
		setGeneration:           set.Generation,
		revisionResourceVersion: existingRevision.ResourceVersion,
	}
	if _, ok := cache.Get(cacheKey); ok {
		return true
	}
	restoredSet, err := ApplyRevision(set, existingRevision)
	if err != nil {
		klog.V(4).InfoS("SetMatchesRevision: ApplyRevision failed, falling back to new revision creation",
			"set", klog.KRef(set.Namespace, set.Name), "err", err)
		return false
	}
	reconstructedPatch, err := getPatch(restoredSet)
	if err != nil {
		klog.V(4).InfoS("SetMatchesRevision: getPatch failed, falling back to new revision creation",
			"set", klog.KRef(set.Namespace, set.Name), "err", err)
		return false
	}
	if bytes.Equal(proposedRevision.Data.Raw, reconstructedPatch) {
		cache.Add(cacheKey, struct{}{})
		return true
	}
	return false
}

// updateStatus updates the status fields of set based on the current and update revisions and instances
func updateStatus(
	status *workloadsv1alpha2.RoleInstanceSetStatus,
	minReadySeconds int32,
	currentRevision *apps.ControllerRevision,
	updateRevision *apps.ControllerRevision,
	instanceLists ...[]*workloadsv1alpha2.RoleInstance) {

	status.Replicas = 0
	status.ReadyReplicas = 0
	status.AvailableReplicas = 0
	status.CurrentReplicas = 0
	status.UpdatedReplicas = 0
	status.UpdatedReadyReplicas = 0

	for _, instances := range instanceLists {
		for i := range instances {
			if instances[i] == nil {
				continue
			}

			// count all instances
			status.Replicas++

			// count ready instances
			if isHealthy(instances[i]) {
				status.ReadyReplicas++
			}

			// count available instances (Ready for at least minReadySeconds)
			if isInstanceAvailable(instances[i], minReadySeconds) {
				status.AvailableReplicas++
			}

			// count current instances
			if getInstanceRevision(instances[i]) == currentRevision.Name {
				status.CurrentReplicas++
			}

			// count updated instances
			if getInstanceRevision(instances[i]) == updateRevision.Name {
				status.UpdatedReplicas++
				// The revision label moves before the RI observes its new spec.
				inst := instances[i]
				if isHealthy(inst) && !instanceinplace.RecreatePodUpdatePending(inst) {
					status.UpdatedReadyReplicas++
				}
			}
		}
	}
}

// isInstanceAvailable returns true if instance is available (Ready for at least minReadySeconds)
func isInstanceAvailable(instance *workloadsv1alpha2.RoleInstance, minReadySeconds int32) bool {
	if !isHealthy(instance) {
		return false
	}

	if minReadySeconds <= 0 {
		return true
	}

	// Check if instance has been ready for minReadySeconds
	for _, cond := range instance.Status.Conditions {
		if cond.Type == workloadsv1alpha2.RoleInstanceReady && cond.Status == v1.ConditionTrue {
			readyTime := cond.LastTransitionTime.Time
			return time.Since(readyTime) >= time.Duration(minReadySeconds)*time.Second
		}
	}

	return false
}

// allowsBurst checks if the RoleInstanceSet allows parallel (burst) instance creation.
// Parallel is the default policy: returns true unless PodManagementPolicy is explicitly
// set to OrderedReady.
func allowsBurst(set *workloadsv1alpha2.RoleInstanceSet) bool {
	return set.Spec.PodManagementPolicy == constants.ParallelPodManagement
}

// getMinReadySeconds returns the minReadySeconds for the InstanceSet
func getMinReadySeconds(set *workloadsv1alpha2.RoleInstanceSet) int32 {
	return set.Spec.MinReadySeconds
}

// getScaleMaxUnavailable returns the maximum unavailable instances during scaling
func getScaleMaxUnavailable(set *workloadsv1alpha2.RoleInstanceSet) (int, error) {
	if set.Spec.Replicas == nil {
		return 1, nil
	}
	if set.Spec.ScaleStrategy.MaxUnavailable == nil {
		return int(*set.Spec.Replicas), nil
	}
	maxUnavailable, err := intstrutil.GetValueFromIntOrPercent(
		set.Spec.ScaleStrategy.MaxUnavailable,
		int(*set.Spec.Replicas),
		false,
	)
	if err != nil {
		return 0, err
	}
	if maxUnavailable < 1 {
		maxUnavailable = 1
	}
	return maxUnavailable, nil
}

// runForAll runs the given function for all items, respecting monotonic mode
func runForAll(items interface{}, fn func(int) (bool, error), monotonic bool) (bool, error) {
	var length int
	switch v := items.(type) {
	case []*workloadsv1alpha2.RoleInstance:
		length = len(v)
	default:
		return false, fmt.Errorf("unsupported type")
	}

	for i := 0; i < length; i++ {
		shouldExit, err := fn(i)
		if err != nil {
			return shouldExit, err
		}
		if shouldExit && monotonic {
			return true, nil
		}
	}
	return false, nil
}

// runForAllWithBreak runs the given function for all items with additional break control
func runForAllWithBreak(items interface{}, fn func(int) (bool, bool, error), monotonic bool) (bool, error) {
	var length int
	switch v := items.(type) {
	case []*workloadsv1alpha2.RoleInstance:
		length = len(v)
	default:
		return false, fmt.Errorf("unsupported type")
	}

	for i := 0; i < length; i++ {
		shouldExit, modified, err := fn(i)
		if err != nil {
			return shouldExit, err
		}
		if shouldExit && monotonic {
			return true, nil
		}
		if modified && monotonic {
			return true, nil
		}
	}
	return false, nil
}
