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

package port_allocator

import (
	"encoding/json"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

const RolePortFieldManager = "ris-role-ports"

// ManagedPortKeys returns the manager's annotation keys. For a general-purpose
// manager, only the keys matching a port declaration are port assignments.
func ManagedPortKeys(set *v1alpha2.RoleInstanceSet, manager string) (sets.Set[string], error) {
	keys := sets.New[string]()
	for _, entry := range set.ManagedFields {
		if entry.Manager != manager || entry.Subresource != "" || entry.FieldsV1 == nil {
			continue
		}
		fields, err := annotationFields(entry.FieldsV1)
		if err != nil {
			return nil, err
		}
		for field := range fields {
			if key, ok := strings.CutPrefix(field, "f:"); ok {
				keys.Insert(key)
			}
		}
	}
	return keys, nil
}

func annotationFields(raw *metav1.FieldsV1) (map[string]json.RawMessage, error) {
	var fields struct {
		Metadata struct {
			Annotations map[string]json.RawMessage `json:"f:annotations"`
		} `json:"f:metadata"`
	}
	if err := json.Unmarshal(raw.Raw, &fields); err != nil {
		return nil, err
	}
	return fields.Metadata.Annotations, nil
}

// CheckPortRepairOwnership protects values declared by another apply manager.
// Update writes (including accidental edits) do not express continuing intent.
func CheckPortRepairOwnership(set *v1alpha2.RoleInstanceSet, key, legacyManager string) error {
	for _, entry := range set.ManagedFields {
		if entry.Operation != metav1.ManagedFieldsOperationApply || entry.Manager == legacyManager || entry.Manager == RolePortFieldManager || entry.Subresource != "" || entry.FieldsV1 == nil {
			continue
		}
		fields, err := annotationFields(entry.FieldsV1)
		if err != nil {
			return err
		}
		if _, found := fields["f:"+key]; found {
			return fmt.Errorf("invalid RoleScoped port %s managed by %s", key, entry.Manager)
		}
	}
	return nil
}
