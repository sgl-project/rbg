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

package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	intstrutil "k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/csaupgrade"
	"k8s.io/utils/integer"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// SummarizeNames formats a bounded list of names for degradation messages.
func SummarizeNames(names []string) string {
	const maxNames = 5
	// Leave room for the recovery instructions when the summary is used in an Event.
	const maxNameBytes = 160
	sample := make([]string, 0, min(len(names), maxNames))
	for _, name := range names[:min(len(names), maxNames)] {
		if len(name) > maxNameBytes {
			name = strings.ToValidUTF8(name[:maxNameBytes-3], "") + "..."
		}
		sample = append(sample, name)
	}
	summary := strings.Join(sample, ", ")
	if len(names) > maxNames {
		return fmt.Sprintf("%s (%d total)", summary, len(names))
	}
	return summary
}

const (
	FieldManager = "rbg"

	ApplySpec   ApplyTarget = "spec"
	ApplyStatus ApplyTarget = "status"
)

type ApplyTarget string

// UpgradeApplyOwnership moves rbg's Update ownership to Apply so later applies
// can prune omitted fields. The generated patch guards resourceVersion. The UID
// test prevents a same-name replacement from inheriting the migration.
// A successful patch refreshes obj's resourceVersion and managedFields in place.
func UpgradeApplyOwnership(ctx context.Context, c client.Client, obj client.Object) error {
	patch, err := csaupgrade.UpgradeManagedFieldsPatch(obj, sets.New(FieldManager), FieldManager)
	if err != nil || patch == nil {
		return err
	}
	var operations []map[string]any
	if err := json.Unmarshal(patch, &operations); err != nil {
		return err
	}
	operations = append([]map[string]any{{
		"op": "test", "path": "/metadata/uid", "value": obj.GetUID(),
	}}, operations...)
	if patch, err = json.Marshal(operations); err != nil {
		return err
	}
	return c.Patch(ctx, obj, client.RawPatch(types.JSONPatchType, patch))
}

// ApplyObjectConfiguration applies the configuration and returns
// the object populated by the API server. Callers can use the returned identity
// without waiting for the informer cache to observe the write.
func ApplyObjectConfiguration(
	ctx context.Context, k8sClient client.Client,
	objApplyConfig interface{}, target ApplyTarget,
) (*unstructured.Unstructured, error) {
	logger := log.FromContext(ctx)
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(objApplyConfig)
	if err != nil {
		logger.Error(err, "Converting obj apply configuration to json.")
		return nil, err
	}
	patch := &unstructured.Unstructured{Object: obj}
	logger.V(1).Info("patch content", "patchObject", patch.Object)

	// Use server side apply and add fieldmanager to the rbg owned fields
	// If there are conflicts in the fields owned by the rbg controller, rbg will obtain the ownership and force override
	// these fields to the ones desired by the rbg controller
	// TODO b/316776287 add E2E test for SSA
	if target == ApplySpec {
		applyConfig := client.ApplyConfigurationFromUnstructured(patch)
		if err := k8sClient.Apply(ctx, applyConfig, client.FieldOwner(FieldManager), client.ForceOwnership); err != nil {
			logger.Error(err, "Using server side apply to patch object")
			return nil, err
		}
		// ApplyConfigurationFromUnstructured retains the same object pointer, so
		// patch now contains the API server response, including UID, resourceVersion,
		// defaults, and admission mutations.
	}

	if target == ApplyStatus {
		// TODO: Use a subresource Apply method once controller-runtime provides one.
		err = k8sClient.Status().Patch(
			ctx, patch, client.Apply,
			&client.SubResourcePatchOptions{
				PatchOptions: client.PatchOptions{
					FieldManager: FieldManager,
					Force:        ptr.To[bool](true),
				},
			},
		)
		if err != nil {
			if apierrors.IsConflict(err) {
				logger.V(1).Info("Conflict applying object status", "err", err)
			} else {
				logger.Error(err, "Using server side apply to patch object status")
			}
			return nil, err
		}
	}

	return patch, nil
}

// CalculatePartitionReplicas returns absolute value of partition for workload. This func can solve some
// corner cases about percentage-type partition, such as:
// - if partition > "0%" and replicas > 0, we will ensure at least 1 old pod is reserved.
// - if partition < "100%" and replicas > 1, we will ensure at least 1 pod is upgraded.
func CalculatePartitionReplicas(partition *intstrutil.IntOrString, replicasPointer *int32) (int, error) {
	if partition == nil {
		return 0, nil
	}

	replicas := 1
	if replicasPointer != nil {
		replicas = int(*replicasPointer)
	}

	// 'roundUp=true' will ensure at least 1 old pod is reserved if partition > "0%" and replicas > 0.
	pValue, err := intstrutil.GetScaledValueFromIntOrPercent(partition, replicas, true)
	if err != nil {
		return pValue, err
	}

	// if partition < "100%" and replicas >= 1, we will ensure at least 1 pod is upgraded.
	if replicas >= 1 && pValue == replicas && partition.Type == intstrutil.String && partition.StrVal != "100%" {
		pValue = replicas - 1
	}

	pValue = integer.IntMax(integer.IntMin(pValue, replicas), 0)
	return pValue, nil
}

// GetRoleReplicasV2 returns the replicas for a role from a v1alpha2 RoleBasedGroup.
func GetRoleReplicasV2(rbg *workloadsv1alpha2.RoleBasedGroup, roleName string) int32 {
	for _, role := range rbg.Spec.Roles {
		if role.Name == roleName {
			if role.Replicas != nil {
				return *role.Replicas
			}
			return 1 // default replicas
		}
	}
	return 0
}

func ParseIntStrAsNonZero(p intstrutil.IntOrString, replicas int32) (int32, error) {
	value, err := intstrutil.GetScaledValueFromIntOrPercent(&p, int(replicas), true)
	if err != nil {
		return 1, err
	} else if value < 1 {
		value = 1
	}
	return int32(value), nil
}

func ABSFloat64(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

func ContainsString(slice []string, str string) bool {
	for _, v := range slice {
		if v == str {
			return true
		}
	}
	return false
}

func PrettyJson(object interface{}) string {
	b, err := json.MarshalIndent(object, "", "    ")
	if err != nil {
		fmt.Printf("ERROR: PrettyJson, %v\n %s\n", err, b)
		return ""
	}
	return string(b)
}

func FilterSystemAnnotations(annotations map[string]string) map[string]string {
	if annotations == nil {
		return nil
	}

	filtered := make(map[string]string)
	for k, v := range annotations {
		if !strings.HasPrefix(k, "deployment.kubernetes.io/revision") &&
			!strings.HasPrefix(k, "rolebasedgroup.workloads.x-k8s.io/") &&
			!strings.HasPrefix(k, "app.kubernetes.io/") {
			filtered[k] = v
		}
	}
	return filtered
}

func FilterSystemLabels(labels map[string]string, ignoredLabelKeys ...string) map[string]string {
	if labels == nil {
		return nil
	}

	filtered := make(map[string]string)
	for k, v := range labels {

		if !strings.HasPrefix(k, "app.kubernetes.io/") &&
			!strings.HasPrefix(k, "rolebasedgroup.workloads.x-k8s.io/") {
			filtered[k] = v
		}
	}
	for _, key := range ignoredLabelKeys {
		delete(filtered, key)
	}
	return filtered

}

func FilterSystemEnvs(envs []corev1.EnvVar) []corev1.EnvVar {
	var filtered []corev1.EnvVar
	for _, env := range envs {
		if !strings.HasPrefix(env.Name, "ROLE_") && env.Name != "GROUP_NAME" {
			filtered = append(filtered, env)
		}
	}
	return filtered
}

// DumpJSON returns the JSON encoding
func DumpJSON(o interface{}) string {
	j, _ := json.Marshal(o)
	return string(j)
}

func NonZeroValue(value int32) int32 {
	if value < 0 {
		return 0
	}
	return value
}

// RoleInMaxSkewCoordinationV2 checks if the given role is part of a MaxSkew coordination
// in v1alpha2. In v1alpha2, coordination rules are managed via separate CoordinatedPolicy
// resources, not embedded in the RoleBasedGroup spec, so this always returns false.
//
// Deprecated: Use RoleInMaxSkewCoordinationV2WithClient instead.
func RoleInMaxSkewCoordinationV2(_ *workloadsv1alpha2.RoleBasedGroup, _ string) bool {
	return false
}

// RoleInMaxSkewCoordinationV2WithClient reports whether roleName belongs to a
// multi-role CoordinatedPolicy rule configuring rollingUpdate.maxSkew for rbg,
// matching calculateRollingUpdateForPolicyRule's active-role scope (both
// roleName and at least one distinct peer must resolve in rbg with replicas > 0).
func RoleInMaxSkewCoordinationV2WithClient(
	ctx context.Context,
	reader client.Reader,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleName string,
) (bool, error) {
	if rbg == nil || reader == nil || roleName == "" || rbg.Name == "" {
		return false, nil
	}
	if GetRoleReplicasV2(rbg, roleName) <= 0 {
		return false, nil
	}

	policy := &workloadsv1alpha2.CoordinatedPolicy{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: rbg.Namespace, Name: rbg.Name}, policy); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err) {
			return false, nil
		}
		return false, err
	}

	for _, rule := range policy.Spec.Policies {
		if rule.Strategy.RollingUpdate == nil || rule.Strategy.RollingUpdate.MaxSkew == nil {
			continue
		}
		var hasRole, hasActivePeer bool
		for _, r := range rule.Roles {
			if r == roleName {
				hasRole = true
			} else if GetRoleReplicasV2(rbg, r) > 0 {
				hasActivePeer = true
			}
			if hasRole && hasActivePeer {
				return true, nil
			}
		}
	}
	return false, nil
}
