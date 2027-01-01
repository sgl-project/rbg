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

package inplaceupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/appscode/jsonpatch"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	componentdiscovery "sigs.k8s.io/rbgs/pkg/component-discovery"
	inplaceutils "sigs.k8s.io/rbgs/pkg/inplace/pod"
	clientdapter "sigs.k8s.io/rbgs/pkg/inplace/pod/clientadapter"
	podinplaceupdate "sigs.k8s.io/rbgs/pkg/inplace/pod/inplaceupdate"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

// ErrNilControllerRevision is returned when a nil revision is split.
var ErrNilControllerRevision = errors.New("cannot split nil ControllerRevision")

// Interface for managing pods in-place update.
type Interface interface {
	CanUpdateInPlace(ctx context.Context, oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) bool
	Refresh(ctx context.Context, pod *v1.Pod, opts *podinplaceupdate.UpdateOptions) podinplaceupdate.RefreshResult
	Update(ctx context.Context, pod *v1.Pod, oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult
	// GetUpdatedContainerNames returns the names of containers that will have their
	// images changed by an in-place update from oldRevision to newRevision for the given pod.
	GetUpdatedContainerNames(ctx context.Context, pod *v1.Pod, oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) []string
}

func New(c client.Client) Interface {
	return &realControl{
		inplaceControl: podinplaceupdate.New(c, instanceutil.RevisionAdapterImpl),
		adp:            clientdapter.NewAdapter(c),
	}
}

type realControl struct {
	inplaceControl podinplaceupdate.Interface
	adp            clientdapter.Adapter
}

func (c *realControl) CanUpdateInPlace(ctx context.Context, oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) bool {
	if opts != nil && opts.ForceRecreate {
		// Gang scheduling also checks members already at the target revision.
		return oldRevision != nil && newRevision != nil && oldRevision.Name == newRevision.Name
	}
	revisions, err := c.groupComponentControllerRevision(ctx, oldRevision, newRevision)
	if err != nil {
		return false
	}
	for componentName, rvHistory := range revisions {
		// A component the old revision lacks is newly added: it has no member
		// Pods to update in place, so it cannot block in-place updates of the
		// existing components. Its member Pods are created by scaling. A nil
		// old component here previously crashed the extension-spec comparison.
		if rvHistory.oldRevision == nil {
			continue
		}
		if revisions.requiresRecreate(componentName, opts) {
			return false
		}
		if !c.componentCanUpdateInPlace(
			rvHistory.GetOldPodTemplateRevision(), rvHistory.GetNewPodTemplateRevision(), opts) {
			return false
		}
	}
	return true
}

func (c *realControl) Refresh(ctx context.Context, pod *v1.Pod, opts *podinplaceupdate.UpdateOptions) podinplaceupdate.RefreshResult {
	// Finishing a superseded grace patch can fail admission indefinitely and
	// prevent the replacement. Current members still need readiness refresh.
	if opts != nil && opts.ForceRecreate && opts.TargetRevision != "" && !instanceutil.EqualToRevisionHash("", pod, opts.TargetRevision) {
		return podinplaceupdate.RefreshResult{}
	}
	return c.inplaceControl.Refresh(pod, opts)
}

func (c *realControl) Update(ctx context.Context, pod *v1.Pod, oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult {
	// Decline even a revision-only patch on an unchanged sibling component.
	if opts != nil && opts.ForceRecreate {
		return podinplaceupdate.UpdateResult{}
	}
	revisions, err := c.groupComponentControllerRevision(ctx, oldRevision, newRevision)
	if err != nil {
		return podinplaceupdate.UpdateResult{UpdateErr: err}
	}
	componentName := instanceutil.GetPodComponentName(pod)
	rvHistory, ok := revisions[componentName]
	if !ok {
		return podinplaceupdate.UpdateResult{UpdateErr: fmt.Errorf("find new type component %s pod", componentName)}
	}
	if revisions.requiresRecreate(componentName, opts) {
		return podinplaceupdate.UpdateResult{}
	}
	oldPodTemplateRevision, newPodTemplateRevision := rvHistory.GetOldPodTemplateRevision(), rvHistory.GetNewPodTemplateRevision()
	changed, err := c.isPodTemplateChanged(oldPodTemplateRevision, newPodTemplateRevision)
	if err != nil {
		return podinplaceupdate.UpdateResult{UpdateErr: err}
	}
	if changed {
		return c.inplaceControl.Update(pod, oldPodTemplateRevision, newPodTemplateRevision, opts)
	}
	newResourceVersion, err := c.onlyUpdateRevision(pod, newRevision)
	if err != nil {
		return podinplaceupdate.UpdateResult{InPlaceUpdate: true, UpdateErr: err}
	}
	return podinplaceupdate.UpdateResult{InPlaceUpdate: true, NewResourceVersion: newResourceVersion}
}

func (c *realControl) GetUpdatedContainerNames(ctx context.Context, pod *v1.Pod, oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) []string {
	componentsRvHistory, err := c.groupComponentControllerRevision(ctx, oldRevision, newRevision)
	if err != nil {
		return nil
	}
	componentName := instanceutil.GetPodComponentName(pod)
	rvHistory, ok := componentsRvHistory[componentName]
	if !ok {
		return nil
	}
	oldPodTemplateRevision := rvHistory.GetOldPodTemplateRevision()
	newPodTemplateRevision := rvHistory.GetNewPodTemplateRevision()
	if opts == nil {
		opts = podinplaceupdate.SetOptionsDefaults(opts)
	}
	spec := opts.CalculateSpec(oldPodTemplateRevision, newPodTemplateRevision, opts)
	if spec == nil {
		return nil
	}
	names := make([]string, 0, len(spec.ContainerImages))
	for name := range spec.ContainerImages {
		names = append(names, name)
	}
	return names
}

type componentRevisions map[string]revisionHistory

func (r componentRevisions) serviceChanged(name string) bool {
	h := r[name]
	return h.oldRevision == nil || h.newRevision == nil || h.oldRevision.serviceName != h.newRevision.serviceName
}

// Pod creation sets the subdomain and injects addresses into immutable env
// vars. Only direct Service dependencies matter, even if a target is rebuilt.
func (r componentRevisions) requiresRecreate(name string, opts *podinplaceupdate.UpdateOptions) bool {
	if r.serviceChanged(name) {
		return true
	}
	if opts != nil && opts.RoleTemplateType == constants.LeaderWorkerSetTemplateType &&
		name == string(constants.WorkerComponentType) && r.serviceChanged(string(constants.LeaderComponentType)) {
		return true
	}
	h := r[name]
	// A malformed directive on one component must not force unrelated
	// components to fall back to recreation.
	old, next := h.oldRevision.discovery, h.newRevision.discovery
	if old == nil || next == nil {
		return true
	}
	if !slices.Equal(old.AddressRefs, next.AddressRefs) || !slices.Equal(old.PortRefs, next.PortRefs) {
		return true
	}
	for _, ref := range next.AddressRefs {
		if r.serviceChanged(ref.Component) {
			return true
		}
	}
	return false
}

func (c *realControl) componentCanUpdateInPlace(oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) bool {
	if opts == nil {
		opts = podinplaceupdate.SetOptionsDefaults(opts)
	}
	return opts.CalculateSpec(oldRevision, newRevision, opts) != nil
}

type componentRevision struct {
	podTemplateRevision *apps.ControllerRevision
	serviceName         string
	discovery           *componentdiscovery.ComponentDiscoveryConfig
}

type revisionHistory struct {
	oldRevision *componentRevision
	newRevision *componentRevision
}

func (r *revisionHistory) GetOldPodTemplateRevision() *apps.ControllerRevision {
	return r.oldRevision.podTemplateRevision
}

func (r *revisionHistory) GetNewPodTemplateRevision() *apps.ControllerRevision {
	return r.newRevision.podTemplateRevision
}

func (c *realControl) groupComponentControllerRevision(ctx context.Context, oldRevision, newRevision *apps.ControllerRevision) (componentRevisions, error) {
	logger := log.FromContext(ctx)
	oldRolesRevisions, err := c.splitComponentControllerRevision(oldRevision)
	if err != nil {
		logger.Error(err, "fail to split old role controllerRevision", "oldRevision", klog.KObj(oldRevision))
		return nil, err
	}
	newRolesRevisions, err := c.splitComponentControllerRevision(newRevision)
	if err != nil {
		logger.Error(err, "fail to split new role controllerRevision", "newRevision", klog.KObj(newRevision))
		return nil, err
	}
	groupRevisions := make(componentRevisions, len(newRolesRevisions))
	for roleType := range newRolesRevisions {
		groupRevisions[roleType] = revisionHistory{
			oldRevision: oldRolesRevisions[roleType],
			newRevision: newRolesRevisions[roleType],
		}
	}
	return groupRevisions, nil
}

func (c *realControl) splitComponentControllerRevision(revision *apps.ControllerRevision) (map[string]*componentRevision, error) {
	if revision == nil {
		return nil, ErrNilControllerRevision
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(revision.Data.Raw, &raw); err != nil {
		return nil, err
	}
	spec := raw["spec"].(map[string]interface{})
	components := spec["components"].([]interface{})

	revisions := make(map[string]*componentRevision, len(components))
	for i := range components {
		component := components[i].(map[string]interface{})
		componentName := component["name"].(string)
		serviceName, _ := component["serviceName"].(string)
		// The injector consumes this directive at creation. Keep it out of
		// metadata patches, including when only its JSON formatting changed.
		template, _ := component["template"].(map[string]interface{})
		metadata, _ := template["metadata"].(map[string]interface{})
		annotations, _ := metadata["annotations"].(map[string]interface{})
		discovery := &componentdiscovery.ComponentDiscoveryConfig{}
		if value, ok := annotations[componentdiscovery.ComponentDiscoveryAnnotationKey].(string); ok {
			// A parse failure leaves discovery nil for requiresRecreate.
			discovery, _ = componentdiscovery.ParseComponentDiscoveryConfig(value)
			delete(annotations, componentdiscovery.ComponentDiscoveryAnnotationKey)
		}
		objCopy := make(map[string]interface{})
		objCopy["spec"] = map[string]interface{}{
			"template": component["template"],
		}
		patch, err := json.Marshal(objCopy)
		if err != nil {
			return nil, err
		}
		revisions[componentName] = &componentRevision{
			podTemplateRevision: &apps.ControllerRevision{
				ObjectMeta: revision.ObjectMeta,
				Data:       runtime.RawExtension{Raw: patch},
			},
			serviceName: serviceName,
			discovery:   discovery,
		}
	}
	return revisions, nil
}

func (c *realControl) isPodTemplateChanged(oldRevision, newRevision *apps.ControllerRevision) (bool, error) {
	ops, err := jsonpatch.CreatePatch(oldRevision.Data.Raw, newRevision.Data.Raw)
	if err != nil {
		return false, err
	}
	return len(ops) != 0, nil
}

func (c *realControl) onlyUpdateRevision(pod *v1.Pod, newRevision *apps.ControllerRevision) (string, error) {
	if err := c.updateInstanceReadyCondition(pod); err != nil {
		return "", err
	}
	var NewResourceVersion string
	retryErr := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		clone, err := c.adp.GetPod(pod.Namespace, pod.Name)
		if err != nil {
			return err
		}
		if clone.Labels == nil {
			clone.Labels = make(map[string]string)
		}
		clone.Labels[apps.ControllerRevisionHashLabelKey] = inplaceutils.GetShortHash(newRevision.Name)
		err = c.adp.UpdatePod(clone)
		NewResourceVersion = clone.ResourceVersion
		return err
	})
	return NewResourceVersion, retryErr
}

func (c *realControl) updateInstanceReadyCondition(pod *v1.Pod) error {
	if !instanceutil.PodContainsReadinessGate(pod, constants.InstancePodReadyConditionType) {
		return nil
	}
	newCondition := v1.PodCondition{
		Type:               constants.InstancePodReadyConditionType,
		LastTransitionTime: metav1.NewTime(time.Now()),
		Status:             v1.ConditionFalse,

		Reason: "StartInstanceUpdate",
	}
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		clone, err := c.adp.GetPod(pod.Namespace, pod.Name)
		if err != nil {
			return err
		}

		inplaceutils.SetPodCondition(clone, newCondition)
		// We only update the ready condition to False, and let Kubelet update it to True
		if newCondition.Status == v1.ConditionFalse {
			inplaceutils.UpdatePodReadyCondition(clone)
		}
		return c.adp.UpdatePodStatus(clone)
	})
}
