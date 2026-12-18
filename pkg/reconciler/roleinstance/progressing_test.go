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

package roleinstance

import (
	stderrors "errors"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/utils/ptr"

	workloadconstants "sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	synccontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/sync"
)

func TestNextRoleInstancePhase(t *testing.T) {
	complete := roleInstancePhaseFacts{podsPresent: true, readySatisfied: true}
	incomplete := roleInstancePhaseFacts{}
	updating := roleInstancePhaseFacts{updateActive: true}
	updatingComplete := roleInstancePhaseFacts{updateActive: false, podsPresent: true, readySatisfied: true}

	cases := []struct {
		name    string
		current workloadsv1alpha2.RoleInstancePhase
		facts   roleInstancePhaseFacts
		want    workloadsv1alpha2.RoleInstancePhase
	}{
		{"creation completes", workloadsv1alpha2.RoleInstancePhaseCreating, complete, workloadsv1alpha2.RoleInstancePhaseRunning},
		{"creation incomplete stays creating", workloadsv1alpha2.RoleInstancePhaseCreating, incomplete, workloadsv1alpha2.RoleInstancePhaseCreating},
		// Target changes during Create convergence fold into Create: no direct edge to Updating/Recovering.
		{"target change during creating folds", workloadsv1alpha2.RoleInstancePhaseCreating, updating, workloadsv1alpha2.RoleInstancePhaseCreating},
		// Pods left over from a superseded target must not let Creating exit to
		// Running before the current target has taken effect.
		{"target change during creating with superseded pods stays creating", workloadsv1alpha2.RoleInstancePhaseCreating,
			roleInstancePhaseFacts{updateActive: true, podsPresent: true, readySatisfied: true},
			workloadsv1alpha2.RoleInstancePhaseCreating},
		{"absent phase with pending update initializes updating", "",
			roleInstancePhaseFacts{updateActive: true, podsPresent: true, readySatisfied: true},
			workloadsv1alpha2.RoleInstancePhaseUpdating},
		{"absent established phase with missing pods initializes recovering", "",
			roleInstancePhaseFacts{previouslyEstablished: true, podsPresent: false},
			workloadsv1alpha2.RoleInstancePhaseRecovering},
		{"absent established phase stays running on readiness drop", "",
			roleInstancePhaseFacts{previouslyEstablished: true, podsPresent: true, readySatisfied: false},
			workloadsv1alpha2.RoleInstancePhaseRunning},
		{"absent new and incomplete enters creating", "", roleInstancePhaseFacts{newInstance: true}, workloadsv1alpha2.RoleInstancePhaseCreating},
		{"absent existing and incomplete stays absent", "", incomplete, ""},
		{"absent and complete enters running", "", complete, workloadsv1alpha2.RoleInstancePhaseRunning},
		{"running enters updating", workloadsv1alpha2.RoleInstancePhaseRunning, updating, workloadsv1alpha2.RoleInstancePhaseUpdating},
		{"running recovers missing pods", workloadsv1alpha2.RoleInstancePhaseRunning, roleInstancePhaseFacts{podsPresent: false}, workloadsv1alpha2.RoleInstancePhaseRecovering},
		{"running stays when only readiness drops", workloadsv1alpha2.RoleInstancePhaseRunning, roleInstancePhaseFacts{podsPresent: true, readySatisfied: false}, workloadsv1alpha2.RoleInstancePhaseRunning},
		{"updating completes", workloadsv1alpha2.RoleInstancePhaseUpdating, updatingComplete, workloadsv1alpha2.RoleInstancePhaseRunning},
		{"updating continues", workloadsv1alpha2.RoleInstancePhaseUpdating, updating, workloadsv1alpha2.RoleInstancePhaseUpdating},
		{"recovery completes", workloadsv1alpha2.RoleInstancePhaseRecovering, complete, workloadsv1alpha2.RoleInstancePhaseRunning},
		{"update interrupts recovery", workloadsv1alpha2.RoleInstancePhaseRecovering, updating, workloadsv1alpha2.RoleInstancePhaseUpdating},
		{"unknown phase completes conservatively", "Weird", complete, workloadsv1alpha2.RoleInstancePhaseRunning},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nextRoleInstancePhase(tc.current, tc.facts)
			if got != tc.want {
				t.Fatalf("nextRoleInstancePhase(%q, %+v) = %q, want %q", tc.current, tc.facts, got, tc.want)
			}
		})
	}
}

func TestClassifyPodOperationErrorAggregates(t *testing.T) {
	forbiddenQuota := apierrors.NewForbidden(
		corev1.Resource("pods"), "ri-1", apierrors.NewBadRequest("pods \"ri-1\" is forbidden: exceeded quota"))
	// Scale can return a Kubernetes error aggregate when a same-name foreign Pod
	// blocks one component and creation of a sibling fails. The aggregate exposes
	// Errors(), not Unwrap(), so apierrors helpers cannot see the contained
	// StatusError without explicit flattening.
	scaleAggregate := utilerrors.NewAggregate([]error{
		stderrors.New("pod ri-0 is not controlled by RoleInstance ri"),
		forbiddenQuota,
	})
	if got := classifyPodOperationError("Create", scaleAggregate); got != workloadsv1alpha2.ReasonPodCreateQuotaExceeded {
		t.Fatalf("classifyPodOperationError(aggregate) = %q, want %q", got, workloadsv1alpha2.ReasonPodCreateQuotaExceeded)
	}

	// Joined errors keep the same behavior: the higher-priority family wins.
	joined := stderrors.Join(
		apierrors.NewServerTimeout(corev1.Resource("pods"), "POST", 1),
		forbiddenQuota,
	)
	if got := classifyPodOperationError("Create", joined); got != workloadsv1alpha2.ReasonPodCreateQuotaExceeded {
		t.Fatalf("classifyPodOperationError(joined) = %q, want %q", got, workloadsv1alpha2.ReasonPodCreateQuotaExceeded)
	}

	// Only unclassifiable constituents stay unclassified.
	unclassified := utilerrors.NewAggregate([]error{
		stderrors.New("pod ri-0 is not controlled by RoleInstance ri"),
		apierrors.NewServerTimeout(corev1.Resource("pods"), "POST", 1),
	})
	if got := classifyPodOperationError("Create", unclassified); got != workloadsv1alpha2.ReasonPodOperationUnclassified {
		t.Fatalf("classifyPodOperationError(unclassified) = %q, want %q", got, workloadsv1alpha2.ReasonPodOperationUnclassified)
	}
}

func TestClassifyPodOperationError(t *testing.T) {
	forbiddenQuota := apierrors.NewForbidden(
		corev1.Resource("pods"), "ri-0", apierrors.NewBadRequest("pods \"ri-0\" is forbidden: exceeded quota"))
	forbiddenRBAC := apierrors.NewForbidden(
		corev1.Resource("pods"), "ri-0", apierrors.NewBadRequest(
			`User "alice" cannot create resource "pods" in API group "" in the namespace "default"`))
	admission := &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    422,
		Reason:  metav1.StatusReasonInvalid,
		Message: "admission webhook \"example\" denied the request",
	}}

	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"quota create", forbiddenQuota, workloadsv1alpha2.ReasonPodCreateQuotaExceeded},
		{"rbac create", forbiddenRBAC, workloadsv1alpha2.ReasonPodCreateForbidden},
		{"admission", admission, workloadsv1alpha2.ReasonPodAdmissionRejected},
		{"forbidden admission detail", apierrors.NewForbidden(
			corev1.Resource("pods"), "ri-0",
			apierrors.NewBadRequest(`admission webhook "example" denied the request`)),
			workloadsv1alpha2.ReasonPodAdmissionRejected},
		{"unclassified", apierrors.NewServerTimeout(corev1.Resource("pods"), "POST", 1), workloadsv1alpha2.ReasonPodOperationUnclassified},
		// A ValidatingAdmissionPolicy with the default reason rejects with 422
		// Invalid and mentions neither a webhook nor a plugin.
		{"validating admission policy", &apierrors.StatusError{ErrStatus: metav1.Status{
			Status:  metav1.StatusFailure,
			Code:    422,
			Reason:  metav1.StatusReasonInvalid,
			Message: `ValidatingAdmissionPolicy 'require-labels' with binding 'check-pods' denied request: metadata.labels: required`,
		}}, workloadsv1alpha2.ReasonPodAdmissionRejected},
		{"pod security admission via forbidden", apierrors.NewForbidden(
			corev1.Resource("pods"), "ri-0", apierrors.NewBadRequest(`violates PodSecurity "restricted:latest"`)),
			workloadsv1alpha2.ReasonPodAdmissionRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyPodOperationError("Create", tc.err)
			if got != tc.want {
				t.Fatalf("classifyPodOperationError = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestComputeInstanceProgressingCondition(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Generation: 3},
	}

	t.Run("blocker outranks activity", func(t *testing.T) {
		conditions := []workloadsv1alpha2.RoleInstanceCondition{{
			Type:    workloadsv1alpha2.RoleInstanceProgressing,
			Status:  corev1.ConditionTrue,
			Reason:  workloadsv1alpha2.ReasonPodCreateQuotaExceeded,
			Message: "exceeded quota",
		}}
		got := computeInstanceProgressingCondition(instance, workloadsv1alpha2.RoleInstancePhaseUpdating, true, conditions, "")
		if got.Status != corev1.ConditionTrue || got.Reason != workloadsv1alpha2.ReasonPodCreateQuotaExceeded {
			t.Fatalf("got %+v", got)
		}
		if got.ObservedGeneration != 3 {
			t.Fatalf("observedGeneration = %d", got.ObservedGeneration)
		}
	})

	t.Run("restart budget exhaustion outranks activity and blockers", func(t *testing.T) {
		exhausted := instance.DeepCopy()
		exhausted.Status.RestartBudgetExhausted = true
		conditions := []workloadsv1alpha2.RoleInstanceCondition{{
			Type:    workloadsv1alpha2.RoleInstanceProgressing,
			Status:  corev1.ConditionTrue,
			Reason:  workloadsv1alpha2.ReasonPodCreateQuotaExceeded,
			Message: "exceeded quota",
		}}
		got := computeInstanceProgressingCondition(exhausted, workloadsv1alpha2.RoleInstancePhaseRecovering, false, conditions, "")
		if got.Status != corev1.ConditionTrue || got.Reason != workloadsv1alpha2.ReasonGroupRestartBudgetExceeded {
			t.Fatalf("got %+v", got)
		}
		if got.Message != synccontrol.GroupRestartBudgetMessage {
			t.Fatalf("message = %q, want %q", got.Message, synccontrol.GroupRestartBudgetMessage)
		}
		if got.ObservedGeneration != 3 {
			t.Fatalf("observedGeneration = %d", got.ObservedGeneration)
		}
	})

	t.Run("activity from phase", func(t *testing.T) {
		got := computeInstanceProgressingCondition(instance, workloadsv1alpha2.RoleInstancePhaseRecovering, false, nil, "")
		if got.Reason != workloadsv1alpha2.ReasonInstanceRecovering {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("exhausted restart budget overrides recovering phase", func(t *testing.T) {
		budgeted := instance.DeepCopy()
		budgeted.Status.RestartBudgetExhausted = true
		got := computeInstanceProgressingCondition(budgeted, workloadsv1alpha2.RoleInstancePhaseRecovering, false, nil, "")
		if got.Status != corev1.ConditionTrue || got.Reason != synccontrol.GroupRestartBudgetExceeded {
			t.Fatalf("got %+v", got)
		}
		if got.Message != synccontrol.GroupRestartBudgetMessage {
			t.Fatalf("message = %q", got.Message)
		}
	})

	t.Run("converged", func(t *testing.T) {
		got := computeInstanceProgressingCondition(instance, workloadsv1alpha2.RoleInstancePhaseRunning, true, nil, "")
		if got.Status != corev1.ConditionFalse || got.Reason != workloadsv1alpha2.ReasonInstanceConverged {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("pods not ready without workflow", func(t *testing.T) {
		got := computeInstanceProgressingCondition(instance, workloadsv1alpha2.RoleInstancePhaseRunning, false, nil, "")
		if got.Status != corev1.ConditionTrue || got.Reason != workloadsv1alpha2.ReasonInstancePodsNotReady {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("unschedulable pods report insufficient resources", func(t *testing.T) {
		got := computeInstanceProgressingCondition(instance, workloadsv1alpha2.RoleInstancePhaseCreating, false, nil,
			"Pod ri-0 is unschedulable: 3 Insufficient cpu")
		if got.Status != corev1.ConditionTrue || got.Reason != workloadsv1alpha2.ReasonInstanceInsufficientResources {
			t.Fatalf("got %+v", got)
		}
		if got.Message != "Pod ri-0 is unschedulable: 3 Insufficient cpu" {
			t.Fatalf("message = %q", got.Message)
		}
		if got.ObservedGeneration != 3 {
			t.Fatalf("observedGeneration = %d", got.ObservedGeneration)
		}
	})

	t.Run("specific blocker outranks insufficient resources", func(t *testing.T) {
		conditions := []workloadsv1alpha2.RoleInstanceCondition{{
			Type:    workloadsv1alpha2.RoleInstanceProgressing,
			Status:  corev1.ConditionTrue,
			Reason:  workloadsv1alpha2.ReasonPodCreateQuotaExceeded,
			Message: "exceeded quota",
		}}
		got := computeInstanceProgressingCondition(instance, workloadsv1alpha2.RoleInstancePhaseCreating, false, conditions,
			"Pod ri-0 is unschedulable")
		if got.Status != corev1.ConditionTrue || got.Reason != workloadsv1alpha2.ReasonPodCreateQuotaExceeded {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("unclassified error does not replace insufficient resources", func(t *testing.T) {
		conditions := []workloadsv1alpha2.RoleInstanceCondition{{
			Type:    workloadsv1alpha2.RoleInstanceProgressing,
			Status:  corev1.ConditionTrue,
			Reason:  workloadsv1alpha2.ReasonPodOperationUnclassified,
			Message: "boom",
		}}
		got := computeInstanceProgressingCondition(instance, workloadsv1alpha2.RoleInstancePhaseCreating, false, conditions,
			"Pod ri-0 is unschedulable")
		if got.Status != corev1.ConditionTrue || got.Reason != workloadsv1alpha2.ReasonInstanceInsufficientResources {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestInstanceProgressingBlockerPriority(t *testing.T) {
	// A scale failure and an update failure can both be recorded in one reconcile;
	// a lower-priority failure appended first must not hide a later permission
	// failure.
	conditions := []workloadsv1alpha2.RoleInstanceCondition{
		{
			Type:    workloadsv1alpha2.RoleInstanceProgressing,
			Status:  corev1.ConditionTrue,
			Reason:  workloadsv1alpha2.ReasonPodOperationUnclassified,
			Message: "scale timeout",
		},
		{
			Type:    workloadsv1alpha2.RoleInstanceProgressing,
			Status:  corev1.ConditionTrue,
			Reason:  workloadsv1alpha2.ReasonPodUpdateForbidden,
			Message: "update forbidden",
		},
	}
	blocker := instanceProgressingBlocker(conditions)
	if blocker == nil || blocker.Reason != workloadsv1alpha2.ReasonPodUpdateForbidden {
		t.Fatalf("highest-priority blocker expected, got %+v", blocker)
	}
}

func TestStableBlockerReason(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
	}
	progressing := func(reason string, observedGeneration int64) []workloadsv1alpha2.RoleInstanceCondition {
		return []workloadsv1alpha2.RoleInstanceCondition{{
			Type:               workloadsv1alpha2.RoleInstanceProgressing,
			Status:             corev1.ConditionTrue,
			Reason:             reason,
			ObservedGeneration: observedGeneration,
		}}
	}
	r := &reconciler{}

	// A confirmed blocker family for the current target is retained.
	instance.Status.Conditions = progressing(workloadsv1alpha2.ReasonPodCreateQuotaExceeded, 2)
	if got := r.stableBlockerReason(instance, workloadsv1alpha2.ReasonPodOperationUnclassified); got != workloadsv1alpha2.ReasonPodCreateQuotaExceeded {
		t.Fatalf("confirmed blocker family must be retained, got %s", got)
	}

	// Activity reasons are not blockers and must not replace an unclassified error.
	instance.Status.Conditions = progressing(workloadsv1alpha2.ReasonInstanceUpdating, 2)
	if got := r.stableBlockerReason(instance, workloadsv1alpha2.ReasonPodOperationUnclassified); got != workloadsv1alpha2.ReasonPodOperationUnclassified {
		t.Fatalf("activity reason must not be retained, got %s", got)
	}

	// A child-readiness reason is not a blocker either.
	instance.Status.Conditions = progressing(workloadsv1alpha2.ReasonInstancePodsNotReady, 2)
	if got := r.stableBlockerReason(instance, workloadsv1alpha2.ReasonPodOperationUnclassified); got != workloadsv1alpha2.ReasonPodOperationUnclassified {
		t.Fatalf("child-readiness reason must not be retained, got %s", got)
	}

	// A stale condition does not describe the current target.
	instance.Status.Conditions = progressing(workloadsv1alpha2.ReasonPodCreateQuotaExceeded, 1)
	if got := r.stableBlockerReason(instance, workloadsv1alpha2.ReasonPodOperationUnclassified); got != workloadsv1alpha2.ReasonPodOperationUnclassified {
		t.Fatalf("stale blocker must not be retained, got %s", got)
	}

	// A specific new error is not rewritten.
	instance.Status.Conditions = progressing(workloadsv1alpha2.ReasonPodCreateQuotaExceeded, 2)
	if got := r.stableBlockerReason(instance, workloadsv1alpha2.ReasonPodCreateForbidden); got != workloadsv1alpha2.ReasonPodCreateForbidden {
		t.Fatalf("specific new error must win, got %s", got)
	}
}

func TestPhaseFacts(t *testing.T) {
	r := &reconciler{}
	size := int32(2)
	bareTopologyPods := func(component string, count int32) []*corev1.Pod {
		pods := make([]*corev1.Pod, 0, count)
		for id := int32(0); id < count; id++ {
			pods = append(pods, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("ri-%s-%d", component, id)}})
		}
		return pods
	}

	t.Run("component size increase without revision change is a spec-driven update", func(t *testing.T) {
		// Component size is excluded from revision patches, so the revisions stay
		// equal after a user increases size; the generation latch proves the new
		// target has not been confirmed ready.
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Generation: 2},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Components: []workloadsv1alpha2.RoleInstanceComponent{{Name: "main", Size: &size}},
			},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				LastReadyGeneration: 1,
			},
		}
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "rev", UpdateRevision: "rev"}
		facts := r.phaseFacts(instance, newStatus, []*corev1.Pod{{}})
		if !facts.updateActive {
			t.Fatal("size-only spec update must be updateActive")
		}
		if facts.podsPresent {
			t.Fatal("one pod for a size-two component is not structurally complete")
		}
	})

	t.Run("independent pod loss without spec change is recovery", func(t *testing.T) {
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Generation: 2},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Components: []workloadsv1alpha2.RoleInstanceComponent{{Name: "main", Size: &size}},
			},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				LastReadyGeneration: 2,
			},
		}
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "rev", UpdateRevision: "rev"}
		facts := r.phaseFacts(instance, newStatus, []*corev1.Pod{{}})
		if facts.updateActive {
			t.Fatal("pod loss without a spec change must not be updateActive")
		}
	})

	t.Run("readyPolicy none still honors the in-place gate", func(t *testing.T) {
		instance := &workloadsv1alpha2.RoleInstance{
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				ReadyPolicy: workloadsv1alpha2.RoleInstanceReadyPolicyTypeNone,
				Components:  []workloadsv1alpha2.RoleInstanceComponent{{Name: "main", Size: ptr.To(int32(1))}},
			},
		}
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "rev", UpdateRevision: "rev"}
		blocked := []*corev1.Pod{{
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type:   workloadconstants.InPlaceUpdateReady,
				Status: corev1.ConditionFalse,
			}}},
		}}
		if facts := r.phaseFacts(instance, newStatus, blocked); facts.readySatisfied {
			t.Fatal("the controller-owned in-place gate must gate phase completion")
		}
		if facts := r.phaseFacts(instance, newStatus, []*corev1.Pod{{}}); !facts.readySatisfied {
			t.Fatal("without the gate condition the None policy is satisfied")
		}
	})

	t.Run("phase completion uses runtime readiness, not external gates", func(t *testing.T) {
		// The externally observed Pod Ready condition includes readiness gates
		// owned outside the controller; they gate serving readiness, not phase
		// completion.
		instance := &workloadsv1alpha2.RoleInstance{
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Components: []workloadsv1alpha2.RoleInstanceComponent{{Name: "main", Size: ptr.To(int32(1))}},
			},
		}
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "rev", UpdateRevision: "rev"}
		externallyGated := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
					{Type: corev1.PodReady, Status: corev1.ConditionFalse},
				},
			},
		}
		if facts := r.phaseFacts(instance, newStatus, []*corev1.Pod{externallyGated}); !facts.readySatisfied {
			t.Fatal("a false external readiness gate must not block phase completion")
		}
	})

	t.Run("in-place gate false blocks phase completion", func(t *testing.T) {
		instance := &workloadsv1alpha2.RoleInstance{
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Components: []workloadsv1alpha2.RoleInstanceComponent{{Name: "main", Size: ptr.To(int32(1))}},
			},
		}
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "rev", UpdateRevision: "rev"}
		blocked := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
					{Type: workloadconstants.InPlaceUpdateReady, Status: corev1.ConditionFalse},
				},
			},
		}
		if facts := r.phaseFacts(instance, newStatus, []*corev1.Pod{blocked}); facts.readySatisfied {
			t.Fatal("the controller-owned in-place gate must block phase completion")
		}
	})

	t.Run("phase completion latch decouples spec updates from full readiness", func(t *testing.T) {
		// An external readiness gate keeps LastReadyGeneration behind the current
		// generation; the phase-completion latch must not reintroduce the same
		// wait for a spec-driven update whose work has converged.
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Generation: 2},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Components: []workloadsv1alpha2.RoleInstanceComponent{{Name: "main", Size: &size}},
			},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				LastReadyGeneration:         1,
				LastPhaseCompleteGeneration: 2,
			},
		}
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "rev", UpdateRevision: "rev"}
		if facts := r.phaseFacts(instance, newStatus, bareTopologyPods("main", 2)); facts.updateActive {
			t.Fatal("a generation confirmed complete by the phase latch is not updateActive")
		}
	})
}

func TestPodsMatchComponentTopology(t *testing.T) {
	newInstance := func(components ...workloadsv1alpha2.RoleInstanceComponent) *workloadsv1alpha2.RoleInstance {
		return &workloadsv1alpha2.RoleInstance{Spec: workloadsv1alpha2.RoleInstanceSpec{Components: components}}
	}
	pod := func(name string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}

	cases := []struct {
		name      string
		instances *workloadsv1alpha2.RoleInstance
		pods      []*corev1.Pod
		want      bool
	}{
		{
			name: "all required slots exist",
			instances: newInstance(
				workloadsv1alpha2.RoleInstanceComponent{Name: "a", Size: ptr.To(int32(2))},
				workloadsv1alpha2.RoleInstanceComponent{Name: "b", Size: ptr.To(int32(1))}),
			pods: []*corev1.Pod{pod("ri-a-0"), pod("ri-a-1"), pod("ri-b-0")},
			want: true,
		},
		{
			name: "total count is unchanged but a required slot is missing",
			// A=2/B=1 becomes A=1/B=2: the old A-1 Pod cannot hide the missing B-1.
			instances: newInstance(
				workloadsv1alpha2.RoleInstanceComponent{Name: "a", Size: ptr.To(int32(1))},
				workloadsv1alpha2.RoleInstanceComponent{Name: "b", Size: ptr.To(int32(2))}),
			pods: []*corev1.Pod{pod("ri-a-0"), pod("ri-a-1"), pod("ri-b-0")},
			want: false,
		},
		{
			name:      "missing required slot",
			instances: newInstance(workloadsv1alpha2.RoleInstanceComponent{Name: "a", Size: ptr.To(int32(2))}),
			pods:      []*corev1.Pod{pod("ri-a-0")},
			want:      false,
		},
		{
			name:      "surplus pod outside the target topology",
			instances: newInstance(workloadsv1alpha2.RoleInstanceComponent{Name: "a", Size: ptr.To(int32(1))}),
			pods:      []*corev1.Pod{pod("ri-a-0"), pod("ri-a-1")},
			want:      false,
		},
		{
			name:      "pod from an undeclared component",
			instances: newInstance(workloadsv1alpha2.RoleInstanceComponent{Name: "a", Size: ptr.To(int32(1))}),
			pods:      []*corev1.Pod{pod("ri-a-0"), pod("ri-b-0")},
			want:      false,
		},
		{
			name:      "no components and no pods",
			instances: newInstance(),
			pods:      nil,
			want:      true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := podsMatchComponentTopology(tc.instances, tc.pods); got != tc.want {
				t.Fatalf("podsMatchComponentTopology = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestInsufficientResourcesMessage(t *testing.T) {
	unschedulable := func(name, message string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type:    corev1.PodScheduled,
				Status:  corev1.ConditionFalse,
				Reason:  corev1.PodReasonUnschedulable,
				Message: message,
			}}},
		}
	}

	t.Run("no pods", func(t *testing.T) {
		if got := insufficientResourcesMessage(nil); got != "" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("pending pod without unschedulable condition is not a blocker", func(t *testing.T) {
		pending := &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
			Type:   corev1.PodScheduled,
			Status: corev1.ConditionFalse,
		}}}}
		if got := insufficientResourcesMessage([]*corev1.Pod{pending}); got != "" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("unschedulable pods are described", func(t *testing.T) {
		pods := []*corev1.Pod{
			unschedulable("ri-0", "0/2 nodes are available: 2 Insufficient cpu."),
			unschedulable("ri-1", "0/2 nodes are available: 2 Insufficient memory."),
		}
		want := "Pod ri-0 is unschedulable: 0/2 nodes are available: 2 Insufficient cpu.; " +
			"Pod ri-1 is unschedulable: 0/2 nodes are available: 2 Insufficient memory."
		if got := insufficientResourcesMessage(pods); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("non-resource unschedulable facts are not resources blockers", func(t *testing.T) {
		// A gang hold or a placement constraint is also Unschedulable, but it is
		// not an insufficient-resources fact and must not point users at capacity.
		pods := []*corev1.Pod{
			unschedulable("ri-0", "0/2 nodes are available: 2 pod group is not ready."),
			unschedulable("ri-1", "0/2 nodes are available: 2 node(s) didn't match node selector."),
		}
		if got := insufficientResourcesMessage(pods); got != "" {
			t.Fatalf("got %q", got)
		}
	})
}
