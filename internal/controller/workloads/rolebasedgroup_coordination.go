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

package workloads

import (
	"context"
	stderrors "errors"
	"fmt"

	"k8s.io/apimachinery/pkg/util/sets"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	"sigs.k8s.io/rbgs/pkg/utils"
)

// Coordinated rollout pacing is split in three, so that each part can be read on its own:
//
//   - The workload layer turns a role's live child into a RolloutProgress value
//     (reconciler.ClassifyRolloutProgress). It knows about ownership, revisions,
//     generations and partitions, and it writes nothing.
//   - planRolloutTargets turns those values into per-role limits. It knows the policy and
//     nothing about the children.
//   - holdRollouts and reconcileRoles act on the result: they hold a child that must stop
//     updating, skip the write of a role that cannot be written safely, and report why.

// roleObservationError is the deferral of a role whose child could not be read. It is kept
// apart from operation failures, because a failed read is not a blocker of the rollout: the
// status path reports it as an incomplete observation.
type roleObservationError struct {
	role string
	err  error
}

func (e *roleObservationError) Error() string {
	return fmt.Sprintf("observe the RoleInstanceSet of role %s: %v", e.role, e.err)
}

func (e *roleObservationError) Unwrap() error { return e.err }

// onlyObservationErrors reports whether every failure is a child that could not be read.
func onlyObservationErrors(failures []error) bool {
	for _, failure := range failures {
		var observation *roleObservationError
		if !stderrors.As(failure, &observation) {
			return false
		}
	}
	return len(failures) > 0
}

// unobservedRoles returns a deferral for every role whose child could not be read. Without
// the child there is nothing to compare a write against, so the role waits for the retry
// while its peers, the later dependency tiers and the cleanup still run.
func unobservedRoles(
	rbg *workloadsv1alpha2.RoleBasedGroup, observations map[string]liveRoleInstanceSet,
) map[string]error {
	deferred := map[string]error{}
	for i := range rbg.Spec.Roles {
		name := rbg.Spec.Roles[i].Name
		if err := observations[name].err; err != nil {
			deferred[name] = &roleObservationError{role: name, err: err}
		}
	}
	return deferred
}

// joinUnreported adds to err the read failures among deferred that err does not carry yet.
// A reconcile can end before it reaches a deferred role, at an unmet dependency or a gang
// failure, and a failed read must still be returned then: it is what schedules the retry.
func joinUnreported(err error, rbg *workloadsv1alpha2.RoleBasedGroup, deferred map[string]error) error {
	for i := range rbg.Spec.Roles {
		var observation *roleObservationError
		if cause := deferred[rbg.Spec.Roles[i].Name]; stderrors.As(cause, &observation) && !stderrors.Is(err, cause) {
			err = stderrors.Join(err, cause)
		}
	}
	return err
}

// rolloutProgressClassifier is implemented by the workload reconcilers that can say how far
// a child is towards the role's desired template.
type rolloutProgressClassifier interface {
	ClassifyRolloutProgress(
		ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
		in reconciler.RolloutProgressInput,
	) reconciler.RolloutProgressResult
}

// rolloutHolder is implemented by the workload reconcilers that can hold a child's updates.
type rolloutHolder interface {
	HoldUpdates(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet) error
}

// pacesRollout reports whether the rule limits the rollout skew between its roles.
func pacesRollout(rule *workloadsv1alpha2.CoordinatedPolicyRule) bool {
	return rule.Strategy.RollingUpdate != nil && rule.Strategy.RollingUpdate.MaxSkew != nil && len(rule.Roles) > 1
}

// classifyRolloutProgress returns the rollout progress of every role a maxSkew rule paces,
// derived from the children read in Step 3. It writes nothing. The capacity status cannot
// serve here: it can still count instances of the previous revision as updated, before the
// new template is applied and until the RoleInstanceSet controller has observed it.
//
// A role that is already deferred, because its child could not be read, is left out.
func (r *RoleBasedGroupReconciler) classifyRolloutProgress(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	policy *workloadsv1alpha2.CoordinatedPolicy,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	expectedRolesRevisionHash map[string]string,
	observations map[string]liveRoleInstanceSet,
	deferred map[string]error,
) map[string]reconciler.RolloutProgressResult {
	pacedRoles := sets.New[string]()
	for i := range policy.Spec.Policies {
		if rule := &policy.Spec.Policies[i]; pacesRollout(rule) {
			pacedRoles.Insert(rule.Roles...)
		}
	}
	capacityReady := make(map[string]int32, len(roleStatuses))
	for i := range roleStatuses {
		capacityReady[roleStatuses[i].Name] = roleStatuses[i].ReadyReplicas
	}

	results := make(map[string]reconciler.RolloutProgressResult, pacedRoles.Len())
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		if !pacedRoles.Has(role.Name) || deferred[role.Name] != nil {
			continue
		}
		observation, ok := observations[role.Name]
		if !ok {
			results[role.Name] = reconciler.RolloutProgressResult{
				DeferErr: fmt.Errorf("missing rollout observation for role %s", role.Name),
			}
			continue
		}
		workloadReconciler, err := r.getOrCreateWorkloadReconciler(ctx, role.GetWorkloadSpec())
		if err != nil {
			results[role.Name] = reconciler.RolloutProgressResult{
				DeferErr: fmt.Errorf("get the workload reconciler of role %s: %w", role.Name, err),
			}
			continue
		}
		classifier, ok := workloadReconciler.(rolloutProgressClassifier)
		if !ok {
			results[role.Name] = reconciler.RolloutProgressResult{
				DeferErr: fmt.Errorf("the workload of role %s does not report rollout progress", role.Name),
			}
			continue
		}
		results[role.Name] = classifier.ClassifyRolloutProgress(ctx, rbg, role, reconciler.RolloutProgressInput{
			Set:              observation.current,
			ExpectedRevision: expectedRolesRevisionHash[role.Name],
			DesiredReplicas:  utils.GetRoleReplicasV2(rbg, role.Name),
			CapacityReady:    capacityReady[role.Name],
		})
	}
	return results
}

// holdRollouts pauses the children whose classification asks for it. It runs as soon as the
// children are classified, because the steps that follow can end the reconcile before the
// role is reached: an unmet dependency, a gang failure or the error of an earlier tier would
// otherwise leave the child updating under a limit nobody can read.
//
// There is no release to match. The ordinary strategy write carries the repaired partition
// and the pause the user asked for in one update, so a child is only released with both
// committed. A hold that cannot be written is added to the role's deferral.
func (r *RoleBasedGroupReconciler) holdRollouts(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	results map[string]reconciler.RolloutProgressResult,
	observations map[string]liveRoleInstanceSet,
) {
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		result, ok := results[role.Name]
		if !ok || !result.HoldUpdates {
			continue
		}
		workloadReconciler, err := r.getOrCreateWorkloadReconciler(ctx, role.GetWorkloadSpec())
		if err == nil {
			holder, ok := workloadReconciler.(rolloutHolder)
			if !ok {
				continue
			}
			err = holder.HoldUpdates(ctx, observations[role.Name].current)
		}
		if err != nil {
			result.DeferErr = stderrors.Join(result.DeferErr, fmt.Errorf("hold the rollout of role %s: %w", role.Name, err))
			results[role.Name] = result
		}
	}
}

// usableRolloutProgress returns the progress values the planner may use and adds every
// other classified role to deferred. A role without a usable result is always deferred, so
// a missing result can never reach the writer as zero progress.
func usableRolloutProgress(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	results map[string]reconciler.RolloutProgressResult,
	deferred map[string]error,
) map[string]reconciler.RolloutProgress {
	progress := make(map[string]reconciler.RolloutProgress, len(results))
	for i := range rbg.Spec.Roles {
		name := rbg.Spec.Roles[i].Name
		result, ok := results[name]
		switch {
		case !ok:
		case result.DeferErr != nil:
			deferred[name] = result.DeferErr
		case result.Progress.State == reconciler.RolloutProgressUnknown:
			deferred[name] = fmt.Errorf("missing rollout progress for role %s", name)
		default:
			progress[name] = result.Progress
		}
	}
	return progress
}

// planRolloutTargets returns how many updated replicas each role of a maxSkew rule may have
// after this reconcile. It returns nil when the rule does not pace: no maxSkew, or fewer
// than two roles with replicas. roles has the rule's roles that have replicas.
//
// It is a calculation over values. A role that is missing from progress is unknown, which is
// what the zero value of RolloutProgress says too.
//
//   - While any role is unknown or waiting, nobody's progress can be compared, so the rule
//     holds: every role keeps the limit already applied to it. An unknown role gets no limit
//     at all here, and its write is deferred by the caller.
//   - Otherwise the next step is computed from the counts. A pending role counts zero
//     updated, an observed role counts what its child reports.
//
// Holding the applied limit is not the same as recomputing it from the updated count. A role
// with ten replicas, three of them updated and a partition of five may already move to five.
// Recomputing from the count would give a partition of seven and take two granted slots
// back, which a stateless set answers by moving updated members to the previous revision.
func planRolloutTargets(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	rule *workloadsv1alpha2.CoordinatedPolicyRule,
	roles sets.Set[string],
	progress map[string]reconciler.RolloutProgress,
) map[string]int32 {
	if !pacesRollout(rule) || roles.Len() <= 1 {
		return nil
	}

	desired := make(map[string]int32, roles.Len())
	hold := false
	for role := range roles {
		desired[role] = utils.GetRoleReplicasV2(rbg, role)
		switch progress[role].State {
		case reconciler.RolloutProgressUnknown, reconciler.RolloutProgressWaiting:
			hold = true
		}
	}

	if hold {
		targets := make(map[string]int32, roles.Len())
		for role := range roles {
			if progress[role].State == reconciler.RolloutProgressUnknown {
				continue
			}
			targets[role] = max(desired[role]-progress[role].Partition, 0)
		}
		return targets
	}

	updated := make(map[string]int32, roles.Len())
	ready := make(map[string]int32, roles.Len())
	for role := range roles {
		updated[role] = progress[role].Updated
		ready[role] = progress[role].Ready
	}
	maxSkew := rule.Strategy.RollingUpdate.MaxSkew.String()
	return calculateNextRollingTarget(&maxSkew, roles, desired, updated, ready)
}
