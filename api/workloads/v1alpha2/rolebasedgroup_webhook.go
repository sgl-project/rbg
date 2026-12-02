/*
Copyright 2025 The RBG Authors.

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
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// SetupWebhookWithManager sets up the conversion, validating and defaulting
// webhooks for RoleBasedGroup with the Manager.
// +kubebuilder:webhook:path=/validate-workloads-x-k8s-io-v1alpha2-rolebasedgroup,mutating=false,failurePolicy=fail,sideEffects=None,groups=workloads.x-k8s.io,resources=rolebasedgroups,verbs=create;update,versions=v1alpha2,name=vrolebasedgroup.kb.io,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/mutate-workloads-x-k8s-io-v1alpha2-rolebasedgroup,mutating=true,failurePolicy=fail,sideEffects=None,groups=workloads.x-k8s.io,resources=rolebasedgroups,verbs=create;update,versions=v1alpha2,name=mrolebasedgroup.kb.io,admissionReviewVersions=v1

func (r *RoleBasedGroup) SetupWebhookWithManager(
	mgr ctrl.Manager,
	enableDeprecatedWorkloadTypes bool,
) error {
	if err := ctrl.NewWebhookManagedBy(mgr).
		For(r).
		WithValidator(&RoleBasedGroupValidator{
			Client:                        mgr.GetClient(),
			APIReader:                     mgr.GetAPIReader(),
			EnableDeprecatedWorkloadTypes: enableDeprecatedWorkloadTypes,
		}).
		Complete(); err != nil {
		return err
	}
	mgr.GetWebhookServer().Register(roleBasedGroupMutatingPath, &webhook.Admission{
		Handler: &roleBasedGroupDefaultingHandler{
			decoder:   admission.NewDecoder(mgr.GetScheme()),
			defaulter: &RoleBasedGroupDefaulter{},
		},
	})
	return nil
}

// SetupWebhookWithManager sets up the validating webhook for CoordinatedPolicy
// with the Manager.
// +kubebuilder:webhook:path=/validate-workloads-x-k8s-io-v1alpha2-coordinatedpolicy,mutating=false,failurePolicy=fail,sideEffects=None,groups=workloads.x-k8s.io,resources=coordinatedpolicies,verbs=create;update,versions=v1alpha2,name=vcoordinatedpolicy.kb.io,admissionReviewVersions=v1

func (r *CoordinatedPolicy) SetupWebhookWithManager(mgr ctrl.Manager, perRoleGangMinimumsSupported bool) error {
	return ctrl.NewWebhookManagedBy(mgr).
		For(r).
		WithValidator(&CoordinatedPolicyValidator{
			PerRoleGangMinimumsSupported: perRoleGangMinimumsSupported,
		}).
		Complete()
}

// SetupWebhookWithManager sets up the validating webhook for
// ClusterEngineRuntimeProfile with the Manager. The validator reads
// references through the uncached API reader so a reference the
// informer cache has not caught up with still freezes the profile.
// CREATE is deliberately not intercepted (KEP-531: create stays
// unrestricted): ValidateCreate is a no-op, so routing CREATE would
// only make profile creation depend on webhook availability under
// failurePolicy: Fail with no enforcement benefit.
// +kubebuilder:webhook:path=/validate-workloads-x-k8s-io-v1alpha2-clusterengineruntimeprofile,mutating=false,failurePolicy=fail,sideEffects=None,groups=workloads.x-k8s.io,resources=clusterengineruntimeprofiles,verbs=update;delete,versions=v1alpha2,name=vclusterengineruntimeprofile.kb.io,admissionReviewVersions=v1

func (r *ClusterEngineRuntimeProfile) SetupWebhookWithManager(mgr ctrl.Manager) error {
	scanner := &engineRuntimeLabelStartupScanner{
		reader:     mgr.GetCache(),
		cache:      mgr.GetCache(),
		retryAfter: 30 * time.Second,
	}
	if err := mgr.Add(scanner); err != nil {
		return err
	}
	return ctrl.NewWebhookManagedBy(mgr).
		For(r).
		WithValidator(&ClusterEngineRuntimeProfileValidator{
			Reader: mgr.GetAPIReader(),
		}).
		Complete()
}

// SetupWebhookWithManager sets up the conversion, validating and defaulting
// webhooks for RoleBasedGroupSet with the Manager.
// +kubebuilder:webhook:path=/validate-workloads-x-k8s-io-v1alpha2-rolebasedgroupset,mutating=false,failurePolicy=fail,sideEffects=None,groups=workloads.x-k8s.io,resources=rolebasedgroupsets,verbs=create;update,versions=v1alpha2,name=vrolebasedgroupset.kb.io,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/mutate-workloads-x-k8s-io-v1alpha2-rolebasedgroupset,mutating=true,failurePolicy=fail,sideEffects=None,groups=workloads.x-k8s.io,resources=rolebasedgroupsets,verbs=create;update,versions=v1alpha2,name=mrolebasedgroupset.kb.io,admissionReviewVersions=v1

func (r *RoleBasedGroupSet) SetupWebhookWithManager(mgr ctrl.Manager, enableDeprecatedWorkloadTypes bool) error {
	return ctrl.NewWebhookManagedBy(mgr).
		For(r).
		WithValidator(&RoleBasedGroupSetValidator{
			EnableDeprecatedWorkloadTypes: enableDeprecatedWorkloadTypes,
		}).
		WithDefaulter(&RoleBasedGroupSetDefaulter{}).
		Complete()
}

// SetupWebhookWithManager sets up the defaulting webhook for RoleInstanceSet
// with the Manager.
// +kubebuilder:webhook:path=/mutate-workloads-x-k8s-io-v1alpha2-roleinstanceset,mutating=true,failurePolicy=fail,sideEffects=None,groups=workloads.x-k8s.io,resources=roleinstancesets,verbs=create;update,versions=v1alpha2,name=mroleinstanceset.kb.io,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-workloads-x-k8s-io-v1alpha2-roleinstanceset,mutating=false,failurePolicy=fail,sideEffects=None,groups=workloads.x-k8s.io,resources=roleinstancesets,verbs=create;update,versions=v1alpha2,name=vroleinstanceset.kb.io,admissionReviewVersions=v1

func (r *RoleInstanceSet) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).
		For(r).
		WithValidator(&RoleInstanceSetValidator{}).
		WithDefaulter(&RoleInstanceSetDefaulter{}).
		Complete()
}
