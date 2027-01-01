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

package v1alpha2

import (
	"context"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// Lifecycle reconfiguration is validated statically. The webhook must not
// cross-check live RoleInstance runtime state, so reassigning a signal key
// between hooks is accepted without any API reader.
func TestRoleInstanceSetValidatorAcceptsLifecycleReconfiguration(t *testing.T) {
	oldSet := &RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "default", UID: "set-uid"},
		Spec: RoleInstanceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "rbg"}},
			RoleInstanceTemplate: RoleInstanceTemplate{
				RoleInstanceSpec: RoleInstanceSpec{
					Lifecycle: &RoleInstanceLifecycle{
						PreUpdate: &RoleInstanceLifecycleHook{
							SignalLabels: map[string]string{"example.com/signal": "true"},
						},
					},
				},
			},
		},
	}
	newSet := oldSet.DeepCopy()
	newSet.Spec.RoleInstanceTemplate.Lifecycle = &RoleInstanceLifecycle{
		PreDelete: &RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"example.com/signal": "true"},
		},
	}

	validator := &RoleInstanceSetValidator{}
	if _, err := validator.ValidateUpdate(context.Background(), oldSet, newSet); err != nil {
		t.Fatalf("ValidateUpdate() error = %v, want static validation only", err)
	}
}

func TestLifecycleSignalRepair(t *testing.T) {
	ctx := context.Background()
	v := &RoleInstanceSetValidator{}
	for name, selector := range map[string]*metav1.LabelSelector{
		"matchLabels": {MatchLabels: map[string]string{"app": "rbg"}},
		"matchExpressions": {MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: "app", Operator: metav1.LabelSelectorOpExists},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			old := &RoleInstanceSet{}
			old.Spec.Selector = selector
			old.Spec.RoleInstanceTemplate.Lifecycle = &RoleInstanceLifecycle{
				PreUpdate: &RoleInstanceLifecycleHook{SignalLabels: map[string]string{"app": "bad value"}},
			}
			next := old.DeepCopy()
			next.Spec.RoleInstanceTemplate.Lifecycle.PreUpdate.SignalLabels["app"] = "wait"
			if _, err := v.ValidateUpdate(ctx, old, next); err != nil {
				t.Errorf("value-only repair rejected: %v", err)
			}
			if err := ValidateRoleInstanceSetLifecycle(next); err == nil {
				t.Fatal("strict validation accepted a remaining selector collision")
			}

			// The same value repair must not mask a newly introduced selector key.
			old.Spec.Selector = nil
			if _, err := v.ValidateUpdate(ctx, old, next); err == nil {
				t.Fatal("new selector collision accepted during value repair")
			}
			next.Spec.RoleInstanceTemplate.Lifecycle.PreUpdate.SignalLabels["app"] = "also invalid"
			if _, err := v.ValidateUpdate(ctx, old, next); err == nil {
				t.Error("new selector collision masked by invalid value")
			}
			next.Spec.Selector = nil
			if _, err := v.ValidateUpdate(ctx, old, next); err != nil {
				t.Fatalf("existing invalid value rule was tightened: %v", err)
			}
		})
	}
}

func TestLifecycleActivationAndRepair(t *testing.T) {
	ctx := context.Background()
	v := &RoleInstanceSetValidator{}
	old := &RoleInstanceSet{}
	old.Annotations = map[string]string{constants.RoleInstancePatternKey: "Stateless"}
	old.Spec.Lifecycle = &RoleInstanceSetLifecycle{}
	old.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{constants.RoleInstanceLifecycleHookStateKey: "x"}}

	active := old.DeepCopy()
	active.Spec.RoleInstanceTemplate.Lifecycle = &RoleInstanceLifecycle{
		PreUpdate: &RoleInstanceLifecycleHook{SignalLabels: map[string]string{"app": "wait"}},
	}
	_, err := v.ValidateUpdate(ctx, old, active)
	for _, want := range []string{"Stateful", "legacy spec.lifecycle", "reserved for RoleInstance"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("activating hooks: got %v, want %q", err, want)
		}
	}

	partial := active.DeepCopy()
	partial.Spec.Lifecycle = nil
	if _, err := v.ValidateUpdate(ctx, active, partial); err != nil {
		t.Fatalf("removing legacy lifecycle: %v", err)
	}
	_, err = v.ValidateUpdate(ctx, partial, active)
	if err == nil || !strings.Contains(err.Error(), "legacy spec.lifecycle") || strings.Contains(err.Error(), "reserved for") {
		t.Fatalf("expected only the reintroduced legacy lifecycle conflict, got %v", err)
	}
}

// The KEP-527 Alpha supports only the native Stateful RoleInstanceSet
// pattern: lifecycle on a Stateless-pattern standalone set is rejected.
func TestRoleInstanceSetValidatorRejectsStatelessPattern(t *testing.T) {
	set := &RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "set",
			Namespace: "default",
			Annotations: map[string]string{
				constants.RoleInstancePatternKey: string(constants.StatelessPattern),
			},
		},
		Spec: RoleInstanceSetSpec{
			RoleInstanceTemplate: RoleInstanceTemplate{
				RoleInstanceSpec: RoleInstanceSpec{
					Lifecycle: &RoleInstanceLifecycle{
						PreUpdate: &RoleInstanceLifecycleHook{
							SignalLabels: map[string]string{"example.com/signal": "true"},
						},
					},
				},
			},
		},
	}

	validator := &RoleInstanceSetValidator{}
	_, err := validator.ValidateCreate(context.Background(), set)
	if err == nil || !strings.Contains(err.Error(), "Stateful RoleInstanceSet pattern") {
		t.Fatalf("ValidateCreate() error = %v, want Stateless pattern rejection", err)
	}
}

func TestStandaloneLifecycleRoutesFirstWriteToValidation(t *testing.T) {
	ctx := context.Background()
	plain := &RoleInstanceSet{}
	defaulter := &RoleInstanceSetDefaulter{}
	if err := defaulter.Default(ctx, plain); err != nil || plain.Labels != nil {
		t.Fatalf("unexpected ordinary set mutation: %v, %v", plain.Labels, err)
	}
	set := plain.DeepCopy()
	set.Spec.RoleInstanceTemplate.Lifecycle = &RoleInstanceLifecycle{PreUpdate: &RoleInstanceLifecycleHook{}}
	if err := defaulter.Default(ctx, set); err != nil {
		t.Fatal(err)
	}
	if set.Labels[constants.RoleInstanceLifecycleConfiguredLabelKey] != "true" {
		t.Fatal("first hook write must select the validating webhook")
	}
	v := &RoleInstanceSetValidator{}
	if _, err := v.ValidateCreate(ctx, set); err == nil {
		t.Fatal("invalid standalone create accepted")
	}
	if _, err := v.ValidateUpdate(ctx, plain, set); err == nil {
		t.Fatal("invalid standalone update accepted")
	}
}

// A lifecycle snapshot persisted while admission was unavailable must stay
// fixable: UPDATE compares violations individually, so metadata-only and
// finalizer-only patches, partial repairs, and updates that introduce a new
// violation behave like the other admission ratchets.
func TestRoleInstanceSetValidatorRatchetsPersistedLifecycleViolations(t *testing.T) {
	ctx := context.Background()
	persisted := &RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "set",
			Namespace:  "default",
			Finalizers: []string{"example.com/keep"},
		},
		Spec: RoleInstanceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "rbg"}},
			RoleInstanceTemplate: RoleInstanceTemplate{
				RoleInstanceSpec: RoleInstanceSpec{
					Lifecycle: &RoleInstanceLifecycle{
						PreUpdate: &RoleInstanceLifecycleHook{SignalLabels: map[string]string{apps.ControllerRevisionHashLabelKey: "wait"}},
						PostReady: &RoleInstanceLifecycleHook{SignalLabels: map[string]string{constants.RBGPrefix + "signal": "true"}},
					},
				},
			},
		},
	}
	validator := &RoleInstanceSetValidator{}

	// Metadata-only cleanup: removing a finalizer and editing metadata must not
	// be rejected by the pre-existing lifecycle violations.
	metadataOnly := persisted.DeepCopy()
	metadataOnly.Finalizers = nil
	metadataOnly.Labels = map[string]string{"team": "a"}
	if _, err := validator.ValidateUpdate(ctx, persisted, metadataOnly); err != nil {
		t.Fatalf("metadata-only update of a persisted invalid lifecycle was rejected: %v", err)
	}

	// Partial repair: fixing one violation while the other stays pre-existing is admitted.
	partial := persisted.DeepCopy()
	partial.Spec.RoleInstanceTemplate.Lifecycle.PostReady = nil
	if _, err := validator.ValidateUpdate(ctx, persisted, partial); err != nil {
		t.Fatalf("partial lifecycle repair was rejected: %v", err)
	}

	// Adding a second violation is still rejected and names the new violation.
	added := persisted.DeepCopy()
	added.Spec.RoleInstanceTemplate.Lifecycle.PreDelete = &RoleInstanceLifecycleHook{
		SignalLabels: map[string]string{"statefulset.kubernetes.io/pod-name": "wait"},
	}
	_, err := validator.ValidateUpdate(ctx, persisted, added)
	if err == nil || !strings.Contains(err.Error(), "statefulset.kubernetes.io/pod-name") {
		t.Fatalf("ValidateUpdate() error = %v, want the new lifecycle violation rejected", err)
	}

	// A fresh violation on a previously valid set is rejected.
	valid := persisted.DeepCopy()
	valid.Spec.RoleInstanceTemplate.Lifecycle = nil
	if _, err := validator.ValidateUpdate(ctx, valid, added); err == nil {
		t.Fatal("new lifecycle violation on a valid set accepted")
	}
}

func TestRoleInstanceSetValidatorRejectsAdditionalSelectorForm(t *testing.T) {
	for _, test := range []struct {
		name      string
		selector  *metav1.LabelSelector
		mutate    func(*metav1.LabelSelector)
		wantError string
	}{
		{
			name:     "MatchLabels gains MatchExpressions",
			selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "rbg"}},
			mutate: func(selector *metav1.LabelSelector) {
				selector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "app", Operator: metav1.LabelSelectorOpExists}}
			},
			wantError: `spec.roleInstanceTemplate.lifecycle.preUpdate.signalLabels[app] collides with owning selector expression "app"`,
		},
		{
			name: "MatchExpressions gains MatchLabels",
			selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "app", Operator: metav1.LabelSelectorOpExists},
			}},
			mutate: func(selector *metav1.LabelSelector) {
				selector.MatchLabels = map[string]string{"app": "rbg"}
			},
			wantError: `spec.roleInstanceTemplate.lifecycle.preUpdate.signalLabels[app] collides with the owning selector`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			oldSet := &RoleInstanceSet{Spec: RoleInstanceSetSpec{
				Selector: test.selector,
				RoleInstanceTemplate: RoleInstanceTemplate{RoleInstanceSpec: RoleInstanceSpec{
					Lifecycle: &RoleInstanceLifecycle{PreUpdate: &RoleInstanceLifecycleHook{
						SignalLabels: map[string]string{"app": "wait"},
					}},
				}},
			}}
			newSet := oldSet.DeepCopy()
			test.mutate(newSet.Spec.Selector)
			_, err := (&RoleInstanceSetValidator{}).ValidateUpdate(context.Background(), oldSet, newSet)
			if err == nil {
				t.Fatal("adding a second selector form for the same key was exempted")
			}
			if err.Error() != test.wantError {
				t.Fatalf("got diagnostic %q, want only the newly added collision %q", err, test.wantError)
			}
		})
	}
}
