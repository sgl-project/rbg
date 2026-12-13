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

package core

import (
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/appscode/jsonpatch"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/kubernetes/pkg/apis/core/validation"
	"k8s.io/utils/integer"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	inplaceutil "sigs.k8s.io/rbgs/pkg/inplace/instance"
	"sigs.k8s.io/rbgs/pkg/inplace/instance/inplaceupdate"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
	pkgutils "sigs.k8s.io/rbgs/pkg/utils"
)

const (
	shortNameLimitation = 63
)

var (
	inPlaceUpdateTemplateSpecPatchRexp = regexp.MustCompile("/spec/template/spec/components/[0-9]+/size")
)

type commonControl struct {
	*workloadsv1alpha2.RoleInstanceSet
}

var _ Control = &commonControl{}

func (c *commonControl) IsInitializing() bool {
	return false
}

func (c *commonControl) Selector() labels.Selector {
	return labels.SelectorFromSet(map[string]string{
		constants.RoleInstanceOwnerLabelKey: string(c.UID),
	})
}

func (c *commonControl) SetRevisionTemplate(revisionSpec map[string]interface{}, template map[string]interface{}) {
	revisionSpec["roleInstanceTemplate"] = template
	template["$patch"] = "replace"
}

func (c *commonControl) ApplyRevisionPatch(patched []byte) (*workloadsv1alpha2.RoleInstanceSet, error) {
	restoredSet := &workloadsv1alpha2.RoleInstanceSet{}
	if err := json.Unmarshal(patched, restoredSet); err != nil {
		return nil, err
	}
	return restoredSet, nil
}

func (c *commonControl) IsReadyToScale() bool {
	return true
}

// NewVersionedInstances builds the instances to create: expectedCurrentCreations
// of the current revision, then the rest of the update revision. A port
// allocation failure stops only the revision it happens in (the rest of that
// revision shares its template and would fail the same way), so a broken
// update revision does not hold back a scale-up of the current revision. The
// instances that were built are returned with the error; when both revisions
// fail, both errors are returned, joined on one line. The caller creates the
// instances and surfaces the error.
func (c *commonControl) NewVersionedInstances(currentSet, updateSet *workloadsv1alpha2.RoleInstanceSet,
	currentRevision, updateRevision string,
	expectedCreations, expectedCurrentCreations int,
	availableIDs []string,
) ([]*workloadsv1alpha2.RoleInstance, error) {
	if expectedCreations <= expectedCurrentCreations {
		return c.newVersionedInstances(currentSet, currentRevision, expectedCreations, &availableIDs)
	}
	newInstances, currentErr := c.newVersionedInstances(currentSet, currentRevision, expectedCurrentCreations, &availableIDs)
	updateInstances, updateErr := c.newVersionedInstances(updateSet, updateRevision, expectedCreations-expectedCurrentCreations, &availableIDs)
	newInstances = append(newInstances, updateInstances...)
	// Both errors are kept (each names its revision) so errors.Is matches either
	// cause, on one line for the Progressing condition and Warning event.
	return newInstances, pkgutils.JoinErrorsOneLine(currentErr, updateErr)
}

// newVersionedInstances builds up to replicas instances of one revision. It
// stops at the first port allocation failure and returns the instances built
// before it along with the error.
func (c *commonControl) newVersionedInstances(set *workloadsv1alpha2.RoleInstanceSet, revision string, replicas int, availableIDs *[]string) ([]*workloadsv1alpha2.RoleInstance, error) {
	var newInstances []*workloadsv1alpha2.RoleInstance
	for i := 0; i < replicas; i++ {
		if len(*availableIDs) == 0 {
			return newInstances, nil
		}
		id := (*availableIDs)[0]
		*availableIDs = (*availableIDs)[1:]

		instance, _ := GenInstanceFromTemplate(&set.Spec.RoleInstanceTemplate, set, metav1.NewControllerRef(set, utils.ControllerKind))
		if err := c.injectNewVersionedInstances(instance, set, revision, id); err != nil {
			return newInstances, err
		}
		newInstances = append(newInstances, instance)
	}
	return newInstances, nil
}

// injectNewVersionedInstances fills in the instance's identity and allocates its
// ports. Every allocation error is returned: PodScoped ports that cannot be
// allocated, an unparsable port allocator config, and RoleScoped ports that are
// missing from the set or invalid. Allocation only happens at creation, so a
// failure is returned rather than creating an instance that would never get
// its ports; none of these is safe to treat as non-fatal.
func (c *commonControl) injectNewVersionedInstances(instance *workloadsv1alpha2.RoleInstance, set *workloadsv1alpha2.RoleInstanceSet, revision string, id string) error {
	// inject metadata
	instance.Name = generateInstanceName(set.Name, id)
	instance.Namespace = set.Namespace
	if instance.Labels == nil {
		instance.Labels = make(map[string]string)
	}
	instance.Labels[constants.RoleInstanceIDLabelKey] = id
	instance.Labels[constants.RoleInstanceOwnerLabelKey] = string(set.UID)
	utils.WriteRevisionHash(instance, revision)

	// inject spec
	inplaceupdate.InjectVersionedRoleInstanceSpec(instance)

	// The candidate's name is not in the error: its ID is regenerated on every
	// retry because it is never created, which would change the Progressing
	// message and defeat the Warning event dedup on a persistent failure.
	if err := portallocator.AllocatePortsForInstance(instance, set); err != nil {
		return fmt.Errorf("failed to allocate ports for a new RoleInstance of revision %s: %w", revision, err)
	}
	return nil
}

func (c *commonControl) IsInstanceUpdatePaused(instance *workloadsv1alpha2.RoleInstance) bool {
	return false
}

func (c *commonControl) IsInstanceUpdateReady(instance *workloadsv1alpha2.RoleInstance, minReadySeconds int32) bool {
	if !utils.IsRunningAndAvailable(instance, minReadySeconds) {
		return false
	}
	condition := inplaceutil.GetRoleInstanceCondition(instance, workloadsv1alpha2.RoleInstanceReady)
	if condition != nil && condition.Status != v1.ConditionTrue {
		return false
	}
	return true
}

func (c *commonControl) GetInstancesSortFunc(instances []*workloadsv1alpha2.RoleInstance, waitUpdateIndexes []int) func(i, j int) bool {
	// not-ready < ready, unscheduled < scheduled, and pending < running
	return func(i, j int) bool {
		return utils.ActiveInstancesAvailableRank{
			Instances:     instances,
			AvailableFunc: func(instance *workloadsv1alpha2.RoleInstance) bool { return c.IsInstanceUpdateReady(instance, 0) },
		}.Less(waitUpdateIndexes[i], waitUpdateIndexes[j])
	}
}

func (c *commonControl) GetUpdateOptions() *inplaceupdate.UpdateOptions {
	opts := &inplaceupdate.UpdateOptions{}
	if c.Spec.UpdateStrategy.InPlaceUpdateStrategy != nil {
		opts.GracePeriodSeconds = c.Spec.UpdateStrategy.InPlaceUpdateStrategy.GracePeriodSeconds
	}
	return opts
}

func (c *commonControl) ValidateInstanceSetUpdate(oldSet, newSet *workloadsv1alpha2.RoleInstanceSet) error {
	if newSet.Spec.UpdateStrategy.Type != workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType {
		return nil
	}

	oldTempJSON, _ := json.Marshal(oldSet.Spec.RoleInstanceTemplate.RoleInstanceSpec)
	newTempJSON, _ := json.Marshal(newSet.Spec.RoleInstanceTemplate.RoleInstanceSpec)
	patches, err := jsonpatch.CreatePatch(oldTempJSON, newTempJSON)
	if err != nil {
		return fmt.Errorf("failed calculate patches between old/new template spec")
	}

	for _, p := range patches {
		if p.Operation == "replace" && inPlaceUpdateTemplateSpecPatchRexp.MatchString(p.Path) {
			return fmt.Errorf("do not allowed to update component size in spec for %s, but found %s %s",
				workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType, p.Operation, p.Path)
		}
	}
	return nil
}

func (c *commonControl) ExtraStatusCalculation(status *workloadsv1alpha2.RoleInstanceSetStatus, instances []*workloadsv1alpha2.RoleInstance) error {
	return nil
}

func generateInstanceName(prefix, id string) string {
	maxPrefixLen := integer.IntMax(integer.IntMin(len(prefix), shortNameLimitation-len(id)-1), 0)
	return fmt.Sprintf("%s-%s", prefix[:maxPrefixLen], id)
}

func GenInstanceFromTemplate(template *workloadsv1alpha2.RoleInstanceTemplate, set *workloadsv1alpha2.RoleInstanceSet, controllerRef *metav1.OwnerReference) (*workloadsv1alpha2.RoleInstance, error) {
	desiredLabels := genInstanceLabelSet(set)
	desiredFinalizers := genInstanceFinalizers(set)
	accessor, err := meta.Accessor(set)
	if err != nil {
		return nil, fmt.Errorf("parentObject does not have ObjectMeta, %v", err)
	}
	prefix := genInstanceNamePrefix(accessor.GetName())

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Labels:       desiredLabels,
			GenerateName: prefix,
			Finalizers:   desiredFinalizers,
		},
	}
	if controllerRef != nil {
		instance.OwnerReferences = append(instance.OwnerReferences, *controllerRef)
	}
	instance.Spec = *template.RoleInstanceSpec.DeepCopy()
	// Propagate selected role-level annotations from RoleInstanceSet to RoleInstance so that
	// instance-level controllers can act on them without access to the parent RBG.
	annotationsToCopy := []string{
		// Gang-scheduling: enables orphan-pod checks and atomic pod recreation.
		constants.RoleInstanceGangSchedulingAnnotationKey,
		// In-place scheduling: injects nodeAffinity for cache reuse on recreation.
		constants.RoleInplaceSchedulingAnnotationKey,
		// In-place scheduling granularity: controls Pod vs Component binding.
		constants.RoleInplaceSchedulingGranularityAnnotationKey,
		// In-place scheduling avoid: hard-excludes nodes carrying a specific label.
		constants.RoleInplaceSchedulingAvoidAnnotationKey,
		// In-place update grace period: drain delay before patching container image.
		constants.RoleInplaceUpdateGracePeriodSecondsKey,
	}
	for _, key := range annotationsToCopy {
		if v, ok := set.Annotations[key]; ok {
			if instance.Annotations == nil {
				instance.Annotations = make(map[string]string)
			}
			instance.Annotations[key] = v
		}
	}
	return instance, nil
}

func genInstanceLabelSet(set *workloadsv1alpha2.RoleInstanceSet) labels.Set {
	desiredLabels := make(labels.Set)
	for k, v := range set.Labels {
		desiredLabels[k] = v
	}
	return desiredLabels
}

func genInstanceFinalizers(set *workloadsv1alpha2.RoleInstanceSet) []string {
	desiredFinalizers := make([]string, len(set.Finalizers))
	copy(desiredFinalizers, set.Finalizers)
	return desiredFinalizers
}

func genInstanceNamePrefix(controllerName string) string {
	// use the dash (if the name isn't too long) to make the instance name a bit prettier
	prefix := fmt.Sprintf("%s-", controllerName)
	if len(validation.ValidatePodName(prefix, true)) != 0 {
		prefix = controllerName
	}
	return prefix
}
