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

package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/openkruise/kruise/pkg/util/requeueduration"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	componentdiscovery "sigs.k8s.io/rbgs/pkg/component-discovery"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	instancecore "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/core"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
	instancepolicy "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/instancepolicy"
)

func (c *realControl) Update(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus, _, updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision, pods []*v1.Pod, inactivePods []*v1.Pod) (time.Duration, error) {
	// Guard direct Update calls as well as the normal Scale -> Update path.
	ctx = WithStatusUnderConstruction(ctx, newStatus)
	if blocked, err := c.reconcileRestartBudgetOnce(ctx, instance, selectedControllerRevision(updateRevision)); blocked || err != nil {
		if err != nil {
			return 0, err
		}
		return RestartBudgetRequeueAfter, nil
	}
	logger := log.FromContext(ctx)
	requeueDuration := requeueduration.Duration{}
	coreControl := instancecore.New(instance)

	waitUpdateComponentPods := make(map[string][]*v1.Pod)
	componentNames := sets.New[string]()
	for _, component := range instance.Spec.Components {
		componentNames.Insert(component.Name)
	}
	// gateUpdateComponentPods holds every owned Pod that still occupies a
	// deletion-gate slot: active outdated Pods — including Pods of components
	// the spec no longer lists, which a deleteAfter reference may still gate
	// on —, terminating (inactive) outdated Pods, and Failed non-terminating
	// outdated Pods, which the scale diff owns deleting. Without this map a
	// deletion gate would release as soon as the gate component's DELETE was
	// accepted instead of when its Pods have actually disappeared. Succeeded
	// non-terminating Pods are deliberately treated as logically gone: nothing
	// guarantees they will ever disappear, and gating on them could wedge the
	// rollout.
	gateUpdateComponentPods := make(map[string][]*v1.Pod)
	for i := range pods {
		pod := pods[i]
		componentName := instanceutil.GetPodComponentName(pod)
		if componentName != "" && !componentNames.Has(componentName) {
			// The component no longer exists in the spec; the scale diff owns
			// deleting these pods. Refreshing or updating them would act on
			// pods that are already scheduled for deletion. An outdated orphan
			// Pod still holds the deletion gate of any dependent that declared
			// deleteAfter on it, so record it as a gate holder.
			if !instanceutil.EqualToRevisionHash("", pod, updateRevision.Name) {
				gateUpdateComponentPods[componentName] = append(gateUpdateComponentPods[componentName], pod)
			}
			continue
		}
		if res := c.inplaceControl.Refresh(ctx, pod, coreControl.GetUpdateOptions()); res.RefreshErr != nil {
			logger.Error(res.RefreshErr, "Instance failed to update pod condition for inplace", "pod", pod.Name)
			return requeueDuration.Get(), res.RefreshErr
		} else if res.DelayDuration > 0 {
			requeueDuration.Update(res.DelayDuration)
		}
		if !instanceutil.EqualToRevisionHash("", pod, updateRevision.Name) {
			waitUpdateComponentPods[componentName] = append(waitUpdateComponentPods[componentName], pod)
		}
	}
	for componentName, componentPods := range waitUpdateComponentPods {
		gateUpdateComponentPods[componentName] = append(gateUpdateComponentPods[componentName], componentPods...)
	}
	for i := range inactivePods {
		pod := inactivePods[i]
		if pod.DeletionTimestamp == nil && pod.Status.Phase != v1.PodFailed {
			continue
		}
		if instanceutil.EqualToRevisionHash("", pod, updateRevision.Name) {
			continue
		}
		// Baseline cleanup from observation: an accepted update-path delete is
		// persisted only through the status under construction. If that write
		// fails or the controller restarts, a still-terminating old
		// incarnation must nevertheless lose its baseline here, or a
		// same-name replacement would inherit a spurious expected-restart
		// allowance once the Pod disappears.
		if pod.DeletionTimestamp != nil {
			dropInPlaceUpdateBaseline(newStatus, pod.Name)
		}
		componentName := instanceutil.GetPodComponentName(pod)
		if componentName == "" {
			continue
		}
		gateUpdateComponentPods[componentName] = append(gateUpdateComponentPods[componentName], pod)
	}
	// Validate every wave component's port-allocator configuration and its
	// required assignments before the first ordered deletion. The ordered
	// loop emits dependents before dependencies, so lazy per-Pod validation
	// could delete a dependent's Pod first and then fail on a dependency's
	// invalid configuration: the replacement for the already-deleted member
	// could not be created until the configuration is fixed. Failing here
	// keeps every old Pod while the configuration is invalid.
	if err := validateWavePortConfigs(instance, waitUpdateComponentPods); err != nil {
		return requeueDuration.Get(), err
	}
	recreatesPods := instancepolicy.EffectiveUpdatePolicy(instance).RecreatesPods()
	ordered, gates, err := orderedUpdateComponents(instance, waitUpdateComponentPods, gateUpdateComponentPods)
	if err != nil {
		return requeueDuration.Get(), err
	}
	for _, componentName := range ordered {
		componentPods := waitUpdateComponentPods[componentName]
		if recreatesPods && !updateDeletionGatesReleased(gates[componentName], gateUpdateComponentPods) {
			// component-depends-on gates member deletion: wait until the Pods
			// gating this component have actually disappeared. The next
			// reconcile, triggered by those deletions, releases this layer. A
			// stuck gate Pod would never fire another event, so requeue as a
			// backstop.
			logger.V(2).Info("Deferring RecreatePod member deletion until the gate Pods disappear; requeueing as a backstop",
				"instance", klog.KObj(instance), "component", componentName)
			requeueDuration.Update(DeletionGateRequeueAfter)
			continue
		}
		for i := range componentPods {
			if duration, err := c.updatePod(ctx, instance, newStatus, updateRevision, revisions, gates, gateUpdateComponentPods, componentPods[i]); err != nil {
				return requeueDuration.Get(), err
			} else if duration > 0 {
				requeueDuration.Update(duration)
			}
		}
	}
	return requeueDuration.Get(), nil
}

func (c *realControl) updatePod(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	newStatus *workloadsv1alpha2.RoleInstanceStatus,
	updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision,
	gates map[string][]string, gatePods map[string][]*v1.Pod, pod *v1.Pod) (time.Duration, error) {
	logger := log.FromContext(ctx)
	var oldRevision *apps.ControllerRevision
	for _, r := range revisions {
		if instanceutil.EqualToRevisionHash("", pod, r.Name) {
			oldRevision = r
			break
		}
	}
	// Validate the port configuration before any deletion path: an invalid
	// config or a missing assignment must fail the update while the old Pod is
	// still present, otherwise the replacement cannot be created either and
	// the member Pod is lost. The old revision is also compared with the
	// current configuration so removed injections are detected.
	missingPorts, err := podMissingAllocatedPorts(instance, pod, oldRevision)
	if err != nil {
		return 0, err
	}
	if oldRevision == nil {
		logger.Info("No matching ControllerRevision found for pod, falling back to ReCreate",
			"pod", klog.KObj(pod),
			"revisionHash", pod.Labels[apps.ControllerRevisionHashLabelKey])
		c.recorder.Eventf(instance, v1.EventTypeWarning, "RevisionNotFound",
			"no matching revision found for pod %s, falling back to recreate", pod.Name)
		return c.deletePodForUpdateWhenGatesReleased(ctx, instance, newStatus, pod, gates, gatePods)
	}
	if instancepolicy.EffectiveUpdatePolicy(instance).RecreatesPods() {
		// RecreatePod policy: replace the Pod instead of updating it in place,
		// even when an in-place update would be possible.
		logger.Info("Instance update policy is RecreatePod, so it will back off to ReCreate", "pod", klog.KObj(pod))
		return c.deletePodForUpdateWhenGatesReleased(ctx, instance, newStatus, pod, gates, gatePods)
	}
	if missingPorts {
		// Port allocations are injected only when a Pod is created. An
		// in-place Pod update would patch at most pod metadata, so the new
		// env, containerPort, or annotation never reaches the running
		// container. Recreate the Pod to converge the allocation.
		logger.Info("Pod is missing its allocated ports, so it will back off to ReCreate", "pod", klog.KObj(pod))
		return c.deletePodForUpdateWhenGatesReleased(ctx, instance, newStatus, pod, gates, gatePods)
	}
	coreControl := instancecore.New(instance)
	opts := coreControl.GetUpdateOptions()
	res := c.inplaceControl.Update(ctx, pod, oldRevision, updateRevision, opts)
	if res.InPlaceUpdate {
		if res.UpdateErr == nil {
			c.recorder.Eventf(instance, v1.EventTypeNormal, "SuccessfulUpdatePodInPlace", "successfully update pod %s in-place", pod.Name)
			instanceutil.ResourceVersionExpectations.Expect(&metav1.ObjectMeta{UID: pod.UID, ResourceVersion: res.NewResourceVersion})
			// Record pre-update RestartCount baselines only for containers that were
			// actually in-place updated (image changed). Non-updated containers should
			// not be protected — their restarts indicate real crashes.
			updatedContainers := c.inplaceControl.GetUpdatedContainerNames(ctx, pod, oldRevision, updateRevision, opts)
			if len(updatedContainers) == 0 {
				klog.Warningf("GetUpdatedContainerNames returned empty for pod %s/%s; baselines will not be recorded", pod.Namespace, pod.Name)
			}
			recordInPlaceUpdateBaselines(pod, newStatus, updatedContainers)
			return res.DelayDuration, nil
		}
		c.recorder.Eventf(instance, v1.EventTypeWarning, "FailedUpdatePodInPlace", "failed to update pod %s in-place: %v", pod.Name, res.UpdateErr)
		return res.DelayDuration, res.UpdateErr
	}
	logger.Info("Instance can not update Pod in-place, so it will back off to ReCreate", "pod", klog.KObj(pod))
	return c.deletePodForUpdateWhenGatesReleased(ctx, instance, newStatus, pod, gates, gatePods)
}

// deletePodForUpdateWhenGatesReleased applies the component-depends-on
// deletion gates to every update-path Pod replacement, not only the
// RecreatePod policy. Under InPlaceIfPossible the Pod is still deleted when an
// in-place update is impossible or its revision is missing; those deletions
// must honor the same ordering as RecreatePod. When a gate still holds, the
// delete is deferred to the reconcile triggered by the gate Pods disappearing.
func (c *realControl) deletePodForUpdateWhenGatesReleased(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	newStatus *workloadsv1alpha2.RoleInstanceStatus, pod *v1.Pod,
	gates map[string][]string, gatePods map[string][]*v1.Pod) (time.Duration, error) {
	componentName := instanceutil.GetPodComponentName(pod)
	if !updateDeletionGatesReleased(gates[componentName], gatePods) {
		log.FromContext(ctx).V(2).Info("Deferring Pod recreation until its component deletion gates are released",
			"pod", klog.KObj(pod), "component", componentName)
		// The gate Pod's own deletion event normally re-triggers the reconcile,
		// but a Pod stuck terminating would never fire one; requeue instead.
		return DeletionGateRequeueAfter, nil
	}
	// Emit the transition event only when the deletion is actually attempted:
	// emitting before the gate check would repeat it on every backstop
	// reconcile while a gate Pod is stuck terminating.
	c.recorder.Eventf(instance, v1.EventTypeNormal, "ReCreateInstance",
		"deleting pod %s to recreate it for the update revision", pod.Name)
	return 0, c.deletePodForUpdate(ctx, instance, newStatus, pod)
}

// podMissingAllocatedPorts reports whether the Pod's port-allocator
// injections do not match the configuration its component now declares:
// either it lacks an allocation or reference the current config assigns, or
// it still carries an injection the current config removed relative to
// oldRevision. Both can only be converged by recreating the Pod: an in-place
// member-Pod update patches at most pod metadata. A nil oldRevision skips the
// removal comparison; such a Pod is recreated through RevisionNotFound anyway.
func podMissingAllocatedPorts(instance *workloadsv1alpha2.RoleInstance, pod *v1.Pod, oldRevision *apps.ControllerRevision) (bool, error) {
	componentName := instanceutil.GetPodComponentName(pod)
	if componentName == "" {
		return false, nil
	}
	for i := range instance.Spec.Components {
		component := &instance.Spec.Components[i]
		if component.Name != componentName {
			continue
		}
		if !portallocator.HasPortAllocatorConfig(&component.Template) {
			// The whole configuration may have been removed. Compare against
			// the old revision so its leftover injections are still detected.
			oldConfig, err := revisionComponentPortConfig(oldRevision, componentName)
			if err != nil {
				return false, err
			}
			return portallocator.RemovedPortInjections(oldConfig, nil), nil
		}
		config, err := portallocator.ParsePortAllocatorConfigFromTemplate(&component.Template)
		if err != nil {
			return false, fmt.Errorf("component %s has an invalid port-allocator config: %w", componentName, err)
		}
		missing, err := portallocator.PodMissingAllocatedPorts(pod, instance, config, componentName)
		if err != nil || missing {
			return missing, err
		}
		oldConfig, err := revisionComponentPortConfig(oldRevision, componentName)
		if err != nil {
			return false, err
		}
		return portallocator.RemovedPortInjections(oldConfig, config), nil
	}
	return false, nil
}

// validateWavePortConfigs parses every wave component's port-allocator
// configuration and checks its required assignments before any ordered
// deletion, so an invalid configuration cannot strand an already-deleted
// dependent without its replacement.
func validateWavePortConfigs(instance *workloadsv1alpha2.RoleInstance, wavePods map[string][]*v1.Pod) error {
	for componentName := range wavePods {
		for i := range wavePods[componentName] {
			if _, err := podMissingAllocatedPorts(instance, wavePods[componentName][i], nil); err != nil {
				return err
			}
		}
	}
	// A reference whose target allocation was removed must fail closed while
	// every old Pod survives: the stale instance annotation is never pruned,
	// so Pods created after the deletion would silently inject the obsolete
	// value. Fixing the reference then converges through RemovedPortInjections.
	return portallocator.ValidateReferencesResolvable(instance)
}

// revisionComponentPortConfig extracts the component's port-allocator config
// from a ControllerRevision patch. Revision patches retain the component
// template, including the port-allocator annotation, so the injections the
// Pod was created with can be compared against the current configuration.
func revisionComponentPortConfig(revision *apps.ControllerRevision, componentName string) (*portallocator.PortAllocatorConfig, error) {
	if revision == nil || len(revision.Data.Raw) == 0 {
		return nil, nil
	}
	patchedInstance := &workloadsv1alpha2.RoleInstance{}
	if err := json.Unmarshal(revision.Data.Raw, patchedInstance); err != nil {
		return nil, fmt.Errorf("failed to parse revision %s for component %s port-allocator config: %w", revision.Name, componentName, err)
	}
	for i := range patchedInstance.Spec.Components {
		component := &patchedInstance.Spec.Components[i]
		if component.Name != componentName {
			continue
		}
		if !portallocator.HasPortAllocatorConfig(&component.Template) {
			return nil, nil
		}
		config, err := portallocator.ParsePortAllocatorConfigFromTemplate(&component.Template)
		if err != nil {
			return nil, fmt.Errorf("component %s has an invalid port-allocator config in revision %s: %w", componentName, revision.Name, err)
		}
		return config, nil
	}
	return nil, nil
}

// deletePodForUpdate removes one member Pod so it is recreated from the
// current instance spec. The delete is addressed by the observed Pod UID: a
// same-name replacement created by a concurrent reconcile must never be
// removed, and an already-deleted incarnation counts as handled. The baseline
// of the old incarnation is dropped only once the delete is accepted (or the
// Pod is already gone): a failed delete must leave the still-running Pod's
// baseline intact.
func (c *realControl) deletePodForUpdate(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus, pod *v1.Pod) error {
	opts := &client.DeleteOptions{}
	if pod.UID != "" {
		uid := pod.UID
		opts.Preconditions = &metav1.Preconditions{UID: &uid}
	}
	if err := c.Delete(ctx, pod, opts); err != nil {
		if apierrors.IsNotFound(err) {
			// The old incarnation is already gone; a replacement is a new
			// incarnation and must not inherit the old baseline.
			dropInPlaceUpdateBaseline(newStatus, pod.Name)
			return nil
		}
		c.recorder.Eventf(instance, v1.EventTypeWarning, "FailedUpdatePodReCreate",
			"failed to delete pod %s for update: %v", pod.Name, err)
		return err
	}
	// The delete was accepted, so the Pod is being replaced by a new
	// incarnation: an old in-place baseline would otherwise grant the new Pod
	// one spurious "expected" restart allowance.
	dropInPlaceUpdateBaseline(newStatus, pod.Name)
	return nil
}

// dropInPlaceUpdateBaseline removes the per-pod in-place update baseline from
// the status under construction. Deleting from a nil map is a no-op.
func dropInPlaceUpdateBaseline(newStatus *workloadsv1alpha2.RoleInstanceStatus, podName string) {
	if newStatus == nil {
		return
	}
	// RestartContainerBaselines is authoritative when populated and the legacy
	// mirror is dual-written alongside it; clear both so a replacement cannot
	// inherit either form of the old incarnation's baseline.
	delete(newStatus.RestartContainerBaselines, podName)
	delete(newStatus.InPlaceUpdateContainerBaselines, podName)
}

// dropForeignInPlaceBaselines removes name-keyed baselines that no longer
// belong to the observed Pod incarnation. A lost status write or a controller
// restart after a replacement was created leaves the old incarnation's
// baseline behind; without this check the replacement would inherit a spurious
// expected-restart allowance. A baseline recorded before PodUID existed (empty
// value) keeps the legacy behavior, and names with no observed Pod are left to
// the creation-time drop.
func dropForeignInPlaceBaselines(newStatus *workloadsv1alpha2.RoleInstanceStatus, pods, inactivePods []*v1.Pod) {
	if newStatus == nil {
		return
	}
	// Read through the getter: RestartContainerBaselines is authoritative when
	// populated, and the legacy InPlaceUpdateContainerBaselines mirror may be
	// stale or absent for objects written by newer controllers.
	baselineView := newStatus.GetRestartContainerBaselines()
	if len(baselineView) == 0 {
		return
	}
	podUIDs := make(map[string]types.UID, len(pods)+len(inactivePods))
	for i := range pods {
		podUIDs[pods[i].Name] = pods[i].UID
	}
	for i := range inactivePods {
		podUIDs[inactivePods[i].Name] = inactivePods[i].UID
	}
	for podName, baselines := range baselineView {
		observedUID, observed := podUIDs[podName]
		if !observed {
			continue
		}
		for _, baseline := range baselines {
			if baseline.PodUID != "" && baseline.PodUID != observedUID {
				dropInPlaceUpdateBaseline(newStatus, podName)
				break
			}
		}
	}
}

// orderedUpdateComponents returns the components holding outdated active Pods
// in the component-depends-on deletion order together with the deletion gates.
// A component is only handed to the update path after the components that gate
// its deletion — its dependents — have been emitted. gatePods extends the
// update wave with terminating (inactive) outdated Pods: they cannot be acted
// on, but they still hold ordering slots and deletion gates open until they
// actually disappear. An unparsable component-depends-on annotation fails
// closed, matching the scale path; dependency cycles fall back to parallel
// deletion after logging.
func orderedUpdateComponents(instance *workloadsv1alpha2.RoleInstance, updatePods, gatePods map[string][]*v1.Pod) ([]string, map[string][]string, error) {
	names := make([]string, 0, len(updatePods))
	for name := range updatePods {
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, nil, nil
	}
	sort.Strings(names)
	startDeps, deleteDeps, err := componentdiscovery.ParseAllComponentDependencies(instance.Spec.Components)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse component dependencies for update: %w", err)
	}
	if !componentdiscovery.HasAnyDependency(instance.Spec.Components) {
		return names, nil, nil
	}
	gates := componentdiscovery.BuildDeletionGates(startDeps, deleteDeps)
	if componentdiscovery.DetectCycle(startDeps) || componentdiscovery.DetectCycle(gates) {
		klog.ErrorS(nil, "component-depends-on graph has a cycle; falling back to parallel update", "instance", klog.KObj(instance))
		return names, nil, nil
	}
	remaining := sets.New[string]()
	for name := range gatePods {
		remaining.Insert(name)
	}
	emitted := sets.New[string]()
	ordered := make([]string, 0, len(names))
	for len(ordered) < len(names) {
		progressed := false
		for _, name := range names {
			if emitted.Has(name) {
				continue
			}
			blocked := false
			for _, dependent := range gates[name] {
				if remaining.Has(dependent) && !emitted.Has(dependent) {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
			emitted.Insert(name)
			ordered = append(ordered, name)
			progressed = true
		}
		if !progressed {
			// This branch is reachable: a gate component can hold only
			// non-updatable evidence — terminating, Failed, or orphan Pods sit
			// in gatePods but never in the update wave — so it is never
			// emitted by this loop while it still blocks a wave component.
			// Emit the remaining components instead of wedging the update path.
			for _, name := range names {
				if !emitted.Has(name) {
					ordered = append(ordered, name)
					emitted.Insert(name)
				}
			}
		}
	}

	return ordered, gates, nil
}

// updateDeletionGatesReleased reports whether every component gating the
// deletion of the named component has no remaining Pods in the update wave,
// including terminating ones. Deletion alone is not enough: the gate stays
// closed until the gating member Pods have actually disappeared. Pods already
// at the update revision are not part of the wave and do not block.
func updateDeletionGatesReleased(gateComponents []string, gatePods map[string][]*v1.Pod) bool {
	for _, gate := range gateComponents {
		if len(gatePods[gate]) > 0 {
			return false
		}
	}
	return true
}

// recordInPlaceUpdateBaselines records the pre-update RestartCount and ImageID
// for containers that were actually in-place updated (image changed) and
// dual-writes both RestartContainerBaselines and the legacy
// InPlaceUpdateContainerBaselines. Only updated containers are recorded so that
// crashes in non-updated containers are still correctly detected. Baselines are
// merged into existing entries to preserve baselines from prior updates of
// different containers (sequential update support).
func recordInPlaceUpdateBaselines(pod *v1.Pod, newStatus *workloadsv1alpha2.RoleInstanceStatus, updatedContainers []string) {
	if len(updatedContainers) == 0 {
		return
	}
	baselines := make(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline)
	for podName, containers := range newStatus.GetRestartContainerBaselines() {
		cCopy := make(map[string]workloadsv1alpha2.ContainerUpdateBaseline, len(containers))
		for cName, b := range containers {
			cCopy[cName] = b
		}
		baselines[podName] = cCopy
	}
	updatedSet := make(map[string]bool, len(updatedContainers))
	for _, name := range updatedContainers {
		updatedSet[name] = true
	}
	// Merge into existing baselines instead of overwriting — preserves
	// baselines from prior in-place updates of different containers.
	existing := baselines[pod.Name]
	if existing == nil {
		existing = make(map[string]workloadsv1alpha2.ContainerUpdateBaseline, len(updatedContainers))
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if updatedSet[cs.Name] {
			existing[cs.Name] = workloadsv1alpha2.ContainerUpdateBaseline{
				RestartCount: cs.RestartCount,
				ImageID:      cs.ImageID,
				PodUID:       pod.UID,
			}
		}
	}
	if len(existing) > 0 {
		baselines[pod.Name] = existing
	}
	newStatus.SetRestartContainerBaselines(baselines)
}
