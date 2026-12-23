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

package constants

// ========== Labels ==========

// GroupSet level labels
const (
	// GroupSetNameLabelKey identifies resources belonging to a specific RoleBasedGroupSet
	GroupSetNameLabelKey = RBGPrefix + "groupset-name"

	// GroupSetIndexLabelKey identifies the index of the RBG within the RBGSet
	GroupSetIndexLabelKey = RBGPrefix + "groupset-index"

	GroupSetRevisionLabelKey = RBGPrefix + "groupset-revision"
)

// Group level labels
const (
	// GroupNameLabelKey identifies resources belonging to a specific RoleBasedGroup
	GroupNameLabelKey  = RBGPrefix + "group-name"
	ManagedLabelKey    = RBGPrefix + "managed"
	ManagedLabelValue  = "true"
	WarmupNameLabelKey = "workloads.x-k8s.io/warmup-name"

	// LegacyGroupNameLabelKey is the group label used in v0.6 workload selectors.
	LegacyGroupNameLabelKey = "rolebasedgroup.workloads.x-k8s.io/name"

	// GroupUIDLabelKey identifies an RBG by a hash of its namespace and name.
	// It is used as the match label for topology affinity.
	GroupUIDLabelKey = RBGPrefix + "group-uid"

	// RBGOwnerUIDLabelKey carries the real Kubernetes UID of the owning
	// RoleBasedGroup. Unlike GroupUIDLabelKey (which is a deterministic hash
	// of namespace/name), this UID is globally unique and changes when the
	// RBG is deleted and recreated. Used by in-place scheduling to isolate
	// node bindings across RBG lifecycles.
	RBGOwnerUIDLabelKey = RBGPrefix + "rbg-owner-uid"

	// GroupRevisionLabelKey is the labels key used to store the revision hash of the
	// RoleBasedGroup Roles's template.
	GroupRevisionLabelKey = RBGPrefix + "group-revision"

	// GroupUniqueHashLabelKey is the legacy exclusive-topology selector key.
	GroupUniqueHashLabelKey = RBGPrefix + "group-unique-hash"
)

// Role level labels
const (
	// RoleNameLabelKey identifies resources belonging to a specific role
	RoleNameLabelKey = RBGPrefix + "role-name"

	// RoleTypeLabelKey identifies the role template type
	RoleTypeLabelKey = RBGPrefix + "role-type"

	// RoleRevisionLabelKeyFmt is the labels key used to store the revision hash of
	// a specific Role template.
	RoleRevisionLabelKeyFmt = RBGPrefix + "role-revision-%s"
)

// RoleInstance level labels
const (
	// RoleInstanceOwnerLabelKey identifies RoleInstance belonging to a specific controller UID
	RoleInstanceOwnerLabelKey = RBGPrefix + "role-instance-owner"

	// RoleInstanceIDLabelKey is a unique id for RoleInstance and its Pods.
	RoleInstanceIDLabelKey = RBGPrefix + "role-instance-id"

	// RoleInstanceNameLabelKey is the name of the RoleInstance.
	RoleInstanceNameLabelKey = RBGPrefix + "role-instance-name"

	// RoleInstanceIndexLabelKey identifies the index of RoleInstance in Role (for ordered scenarios)
	RoleInstanceIndexLabelKey = RBGPrefix + "role-instance-index"

	// RoleInstanceDeleteLabelKey is a label used to mark that the RoleInstance should be deleted.
	RoleInstanceDeleteLabelKey = RBGPrefix + "role-instance-delete"

	// PodGangDeleteLabelKey marks a Pod that a whole-gang replacement selected
	// for deletion. The controller adds it to existing member Pods before the
	// delete phase; Pods created after that phase never carry it.
	PodGangDeleteLabelKey = RBGPrefix + "pod-gang-delete"
	// PodGangDeleteLabelValue is the marker value of PodGangDeleteLabelKey.
	PodGangDeleteLabelValue = "true"
)

// LegacyPodLabelKeys returns the Pod labels shared by cache admission and label migration.
func LegacyPodLabelKeys() [4]string {
	return [4]string{GroupNameLabelKey, RoleInstanceNameLabelKey, WarmupNameLabelKey, LegacyGroupNameLabelKey}
}

// Component level labels
const (
	// ComponentNameLabelKey identifies the component name (e.g., leader/worker/coordinator)
	ComponentNameLabelKey = RBGPrefix + "component-name"

	// ComponentIDLabelKey identifies the component instance index within the Instance
	ComponentIDLabelKey = RBGPrefix + "component-id"

	// ComponentSizeLabelKey identifies the component replica count
	ComponentSizeLabelKey = RBGPrefix + "component-size"

	// ComponentIndexLabelKey identifies the component instance index
	// for LWS workloads this maps to:
	// - leader's ComponentIndexLabelKey = 0
	// - worker's ComponentIndexLabelKey = ComponentIDKey.value + 1
	ComponentIndexLabelKey = RBGPrefix + "component-index"
)
