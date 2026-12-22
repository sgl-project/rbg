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
	"errors"
	"fmt"
	"slices"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

// Keep planned replacements separate from Restarting and its budget/backoff.
// Only the RI carries this intent. No Pod template or revision data changes.
const gangReplacementKey = "rbg.workloads.x-k8s.io/gang-replacement"

// GangReplacementMembers returns the old Pod identities selected for deletion.
func GangReplacementMembers(instance *workloadsv1alpha2.RoleInstance) (map[string]types.UID, error) {
	raw := instance.Annotations[gangReplacementKey]
	if raw == "" {
		return nil, nil
	}
	var members map[string]types.UID
	if err := json.Unmarshal([]byte(raw), &members); err != nil {
		return nil, fmt.Errorf("invalid gang replacement: %w", err)
	}
	return members, nil
}

func (c *realControl) writeGangReplacement(ctx context.Context, fresh *workloadsv1alpha2.RoleInstance, members map[string]types.UID) error {
	base := fresh.DeepCopy()
	if len(members) == 0 {
		delete(fresh.Annotations, gangReplacementKey)
	} else {
		data, err := json.Marshal(members)
		if err != nil {
			return err
		}
		fresh.Annotations[gangReplacementKey] = string(data)
	}
	return c.Patch(ctx, fresh, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (c *realControl) startGangReplacement(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod, revision string) error {
	fresh, err := c.readBudgetInstance(ctx, instance)
	if err != nil {
		return err
	}
	if fresh.DeletionTimestamp != nil || !isGangSchedulingEnabled(fresh) ||
		fresh.Annotations[gangReplacementKey] != instance.Annotations[gangReplacementKey] {
		return nil
	}
	// A new target can supersede a partial refill. resumeGangReplacement
	// already drained the previous UIDs, so preserve only its planned gaps.
	members, err := GangReplacementMembers(fresh)
	if err != nil {
		return err
	}
	if members == nil {
		members = make(map[string]types.UID, len(pods))
	}
	for _, pod := range pods {
		if pod.UID == "" || !metav1.IsControlledBy(pod, fresh) {
			return fmt.Errorf("cannot establish gang member identity for %s", pod.Name)
		}
		live := &v1.Pod{}
		err := c.apiReader.Get(ctx, client.ObjectKeyFromObject(pod), live)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err != nil || live.UID != pod.UID || live.DeletionTimestamp != nil || !metav1.IsControlledBy(live, fresh) {
			// A loss before intent was recorded must pass the ordinary budget check.
			_, err = c.reconcileRestartBudget(ctx, instance, revision)
			return err
		}
		members[pod.Name] = pod.UID
	}
	// Wait for the RI informer to observe this write before the first DELETE.
	return c.writeGangReplacement(ctx, fresh, members)
}

// Retry the observation itself: the replacement may disappear before a retry.
// A newer selection for the same name must retain its own exemption.
func (c *realControl) retireGangMembers(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, retired map[string]types.UID) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		fresh, err := c.readBudgetInstance(ctx, instance)
		if err != nil || fresh.DeletionTimestamp != nil {
			return err
		}
		members, err := GangReplacementMembers(fresh)
		if err != nil {
			return err
		}
		before := len(members)
		for name, uid := range retired {
			if members[name] == uid {
				delete(members, name)
			}
		}
		if len(members) == before {
			return nil
		}
		return c.writeGangReplacement(ctx, fresh, members)
	})
}

// resumeGangReplacement runs before failure detection. Once the old UIDs
// drain, ordinary topology scaling fills the gaps. Retire each missing-slot
// exemption as soon as its replacement is observed.
func (c *realControl) resumeGangReplacement(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, active, inactive []*v1.Pod) (bool, error) {
	fresh, err := c.readBudgetInstance(ctx, instance)
	if err != nil {
		return true, err
	}
	if fresh.DeletionTimestamp != nil || fresh.Annotations[gangReplacementKey] != instance.Annotations[gangReplacementKey] {
		return true, nil
	}
	members, err := GangReplacementMembers(fresh)
	if err != nil {
		return true, err
	}
	// A different cached UID may predate the selected Pod.
	observed := make(map[string]types.UID, len(active)+len(inactive))
	for _, p := range slices.Concat(active, inactive) {
		observed[p.Name] = p.UID
	}
	remaining := make(map[string]types.UID)
	for _, component := range instance.Spec.Components {
		if component.Size == nil {
			continue
		}
		for i := int32(0); i < *component.Size; i++ {
			name := instanceutil.FormatComponentPodName(instance.Name, component.Name, i, instance.GetRoleTemplateType())
			if uid := members[name]; uid != "" {
				remaining[name] = uid
			}
		}
	}
	// Delete all selected UIDs, but only desired slots gate creation.
	if draining, err := c.drainGangMembers(ctx, fresh, members, observed, remaining); draining || err != nil {
		return true, err
	}
	if len(remaining) != len(members) || len(members) == 0 {
		return true, c.writeGangReplacement(ctx, fresh, remaining)
	}
	return false, nil
}

func (c *realControl) drainGangMembers(ctx context.Context, fresh *workloadsv1alpha2.RoleInstance, members, observed, desired map[string]types.UID) (bool, error) {
	var pending []*v1.Pod
	var readErr error
	retired := make(map[string]types.UID)
	draining := false
	for name, uid := range members {
		if uid == "" {
			return true, fmt.Errorf("empty UID for gang member %s", name)
		}
		pod := &v1.Pod{}
		err := c.apiReader.Get(ctx, client.ObjectKey{Namespace: fresh.Namespace, Name: name}, pod)
		if err != nil && !apierrors.IsNotFound(err) {
			readErr = errors.Join(readErr, err)
			continue
		}
		// Wait for stale informer entries too, so neither restart detection
		// nor a second replacement decision can act on the retired UID.
		if desired[name] == uid && observed[name] == uid {
			draining = true
		}
		if err != nil || pod.UID != uid {
			if err == nil && pod.UID != "" && metav1.IsControlledBy(pod, fresh) {
				retired[name] = uid
			}
			continue
		}
		if !metav1.IsControlledBy(pod, fresh) {
			readErr = errors.Join(readErr, fmt.Errorf("gang member %s changed owner", name))
			continue
		}
		if desired[name] == uid {
			draining = true
		}
		if pod.DeletionTimestamp == nil {
			pending = append(pending, pod)
		}
	}
	if len(retired) > 0 {
		draining = true
		if err := c.retireGangMembers(ctx, fresh, retired); err != nil {
			return true, errors.Join(readErr, err)
		}
	}
	if readErr != nil {
		return true, readErr
	}
	if len(pending) > 0 {
		// Rebuild the in-memory bindings from live members after a restart.
		RecordNodeBindings(c.bindings, fresh, pending)
		_, err := c.deletePods(ctx, fresh, pending)
		return true, err
	}
	return draining, nil
}
