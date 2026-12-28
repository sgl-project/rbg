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

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

const gangPlanKey = constants.RBGPrefix + "gang-rebuild-plan"

type gangPlan struct {
	Owner      types.UID            `json:"owner"`
	Generation int64                `json:"generation"`
	Pods       map[string]types.UID `json:"pods"`
}

// A new leader cannot infer from a missing slot alone whether a DELETE was
// planned. Revalidate the marker live (the informer can lag its removal),
// then settle each old incarnation like an interrupted DELETE before charging
// the budget. An active original Pod has no exemption.
func (c *realControl) restoreGangPlan(ctx context.Context, ri *workloadsv1alpha2.RoleInstance) error {
	if ri.Annotations[gangPlanKey] == "" || gangDeletesFor(ri) != nil {
		return nil
	}
	fresh, err := c.readBudgetInstance(ctx, ri)
	if err != nil {
		return err
	}
	raw := fresh.Annotations[gangPlanKey]
	ri.Annotations[gangPlanKey] = raw
	if raw == "" || !IsGangSchedulingEnabled(ri) {
		return nil
	}
	var plan gangPlan
	if json.Unmarshal([]byte(raw), &plan) != nil || plan.Owner != ri.UID || plan.Generation != ri.Generation {
		return nil
	}
	if d := newGangDeletes(ri); d != nil && len(plan.Pods) > 0 {
		d.uncertain = plan.Pods
		plannedGangDeletes.Store(instanceKey(ri), d)
	}
	return nil
}

// Write the intended old UIDs before issuing any DELETE. After the batch,
// keep only accepted or ambiguous requests. A successful create ends the
// durable exemption immediately, even if the informer has not caught up.
func (c *realControl) saveGangPlan(ctx context.Context, ri *workloadsv1alpha2.RoleInstance, candidates []*v1.Pod) error {
	plan := gangPlan{Owner: ri.UID, Generation: ri.Generation, Pods: map[string]types.UID{}}
	if IsGangSchedulingEnabled(ri) && ri.Spec.GetRestartPolicy() == workloadsv1alpha2.RecreateRoleInstanceOnPodRestart {
		if d := gangDeletesFor(ri); d != nil {
			for name, uid := range d.pods {
				if !d.replacements[name] {
					plan.Pods[name] = uid
				}
			}
			for name, uid := range d.uncertain {
				plan.Pods[name] = uid
			}
		}
		for _, pod := range candidates {
			if pod.UID != "" && metav1.IsControlledBy(pod, ri) && IsDesiredMember(ri, pod) {
				plan.Pods[pod.Name] = pod.UID
			}
		}
	}
	raw := ""
	if len(plan.Pods) > 0 {
		data, err := json.Marshal(plan)
		if err != nil {
			return err
		}
		raw = string(data)
	}
	if raw == ri.Annotations[gangPlanKey] {
		return nil
	}
	fresh, err := c.readBudgetInstance(ctx, ri)
	if err != nil {
		return err
	}
	if fresh.DeletionTimestamp != nil || (raw != "" && !IsGangSchedulingEnabled(fresh)) || fresh.Annotations[gangPlanKey] != ri.Annotations[gangPlanKey] {
		return fmt.Errorf("RoleInstance gang rebuild plan changed during reconcile")
	}
	base := fresh.DeepCopy()
	if raw == "" {
		delete(fresh.Annotations, gangPlanKey)
	} else {
		fresh.Annotations[gangPlanKey] = raw
	}
	if err := c.Patch(ctx, fresh, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("persist gang rebuild plan: %w", err)
	}
	if raw == "" {
		delete(ri.Annotations, gangPlanKey)
	} else {
		ri.Annotations[gangPlanKey] = raw
	}
	return nil
}
