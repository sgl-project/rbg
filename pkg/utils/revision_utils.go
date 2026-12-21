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
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"hash"
	"hash/fnv"
	"sort"

	"github.com/davecgh/go-spew/spew"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/klog/v2"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

const (
	DefaultRevisionHistoryLimit = 5
	replacePatchDirective       = "replace"
)

// ListRevisions lists all ControllerRevisions matching selector and owned by parent or no other
// controller. If the returned error is nil the returned slice of ControllerRevisions is valid. If the
// returned error is not nil, the returned slice is not valid.
func ListRevisions(
	ctx context.Context, k8sClient client.Client, parent metav1.Object, selector labels.Selector,
) ([]*appsv1.ControllerRevision, error) {
	// List all revisions in the namespace that match the selector
	revisionList := new(appsv1.ControllerRevisionList)
	err := k8sClient.List(
		ctx, revisionList, client.InNamespace(parent.GetNamespace()), client.MatchingLabelsSelector{Selector: selector},
	)
	if err != nil {
		return nil, err
	}
	history := revisionList.Items
	var owned []*appsv1.ControllerRevision
	for i := range history {
		ref := metav1.GetControllerOfNoCopy(&history[i])
		if ref == nil || ref.UID == parent.GetUID() {
			owned = append(owned, &history[i])
		}

	}
	return owned, err
}

func GetHighestRevision(revisions []*appsv1.ControllerRevision) *appsv1.ControllerRevision {
	count := len(revisions)
	if count <= 0 {
		return nil
	}

	max := int64(0)
	var maxRevision *appsv1.ControllerRevision
	for _, revision := range revisions {
		if max <= revision.Revision {
			max = revision.Revision
			maxRevision = revision
		}
	}
	return maxRevision
}

func EqualRevision(lhs, rhs *appsv1.ControllerRevision) bool {
	if lhs == nil || rhs == nil {
		return lhs == rhs
	}

	return bytes.Equal(lhs.Data.Raw, rhs.Data.Raw) && apiequality.Semantic.DeepEqual(lhs.Data.Object, rhs.Data.Object)
}

// MaxRevisionEqualityCacheEntries is the LRU cache size for semantic revision equality results.
const MaxRevisionEqualityCacheEntries = 10000

// revisionEqualityCacheKey uniquely identifies a semantic equality result by
// combining the RBG UID, the RBG generation (spec revision), and the
// ResourceVersion of the existing ControllerRevision being compared.
type revisionEqualityCacheKey struct {
	rbgUID                  types.UID
	rbgGeneration           int64
	revisionResourceVersion string
}

// SetMatchesRevision returns true if the proposedRevision (generated from the
// current RBG spec) semantically matches the existingRevision, even when their
// raw bytes differ due to serialization changes across client-go versions
// (e.g., "creationTimestamp": null vs omitted).
//
// It works by applying the existing revision back to the RBG, re-generating a
// patch with the current serialization format, and comparing the raw bytes.
// Results are cached in the provided LRU cache to avoid expensive
// reconstruction on every reconcile.
// This function adapts the approach in https://github.com/kubernetes/kubernetes/pull/135017.
func SetMatchesRevision(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	proposedRevision *appsv1.ControllerRevision,
	existingRevision *appsv1.ControllerRevision,
	cache *lru.Cache,
) bool {
	if existingRevision == nil || proposedRevision == nil || cache == nil {
		return false
	}

	cacheKey := revisionEqualityCacheKey{
		rbgUID:                  rbg.UID,
		rbgGeneration:           rbg.Generation,
		revisionResourceVersion: existingRevision.ResourceVersion,
	}
	if _, ok := cache.Get(cacheKey); ok {
		return true
	}

	latestRbg, err := ApplyRevision(rbg, existingRevision)
	if err != nil {
		klog.V(4).InfoS("SetMatchesRevision: ApplyRevision failed, falling back to new revision creation",
			"rbg", klog.KRef(rbg.Namespace, rbg.Name), "err", err)
		return false
	}

	reconstructedPatch, err := getRBGPatch(latestRbg)
	if err != nil {
		klog.V(4).InfoS("SetMatchesRevision: getRBGPatch failed, falling back to new revision creation",
			"rbg", klog.KRef(rbg.Namespace, rbg.Name), "err", err)
		return false
	}

	if bytes.Equal(proposedRevision.Data.Raw, reconstructedPatch) {
		cache.Add(cacheKey, struct{}{})
		return true
	}
	return false
}

// ApplyRevision deserializes the historical RBG Roles data stored in a ControllerRevision and applies it to the current RBG.
// Note: The ControllerRevision does not store the actual Role replica counts. After deserialization, the replica counts from the current RBG Roles are used.
// If a Role from the historical ControllerRevision does not exist in the current RBG, its replica count will default to 1.
func ApplyRevision(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	revision *appsv1.ControllerRevision) (*workloadsv1alpha2.RoleBasedGroup, error) {
	currentRolesReplicas := make(map[string]int32)
	currentExclusions := make(map[string]string)
	for _, role := range rbg.Spec.Roles {
		currentRolesReplicas[role.Name] = *role.Replicas
		if value, ok := role.Annotations[constants.ExcludedOrdinalsAnnotationKey]; ok {
			currentExclusions[role.Name] = value
		}
	}
	str := &bytes.Buffer{}
	err := unstructured.UnstructuredJSONScheme.Encode(rbg, str)
	if err != nil {
		return nil, err
	}
	patched, err := strategicpatch.StrategicMergePatch(str.Bytes(), revision.Data.Raw, rbg)
	if err != nil {
		return nil, err
	}
	restoredRbg := &workloadsv1alpha2.RoleBasedGroup{}
	if err = json.Unmarshal(patched, restoredRbg); err != nil {
		return nil, err
	}
	for i := range restoredRbg.Spec.Roles {
		role := &restoredRbg.Spec.Roles[i]
		delete(role.Annotations, constants.ExcludedOrdinalsAnnotationKey)
		if value, ok := currentExclusions[role.Name]; ok {
			if role.Annotations == nil {
				role.Annotations = map[string]string{}
			}
			role.Annotations[constants.ExcludedOrdinalsAnnotationKey] = value
		}
		if len(role.Annotations) == 0 {
			role.Annotations = nil
		}
		currentNum, exist := currentRolesReplicas[restoredRbg.Spec.Roles[i].Name]
		if exist {
			restoredRbg.Spec.Roles[i].Replicas = &currentNum
		} else {
			restoredRbg.Spec.Roles[i].Replicas = ptr.To(int32(1))
		}
	}

	return restoredRbg, nil
}

func CleanExpiredRevision(
	ctx context.Context, client client.Client,
	rbg *workloadsv1alpha2.RoleBasedGroup) ([]*appsv1.ControllerRevision, error) {
	selector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{
		MatchLabels: map[string]string{
			constants.GroupNameLabelKey: rbg.Name,
		},
	})
	if err != nil {
		return nil, err
	}
	revisions, err := ListRevisions(ctx, client, rbg, selector)
	if err != nil {
		return nil, err
	}
	// todo: Use the default value temporarily, and add new attribute fields in RBG later
	exceedNum := len(revisions) - DefaultRevisionHistoryLimit
	if exceedNum <= 0 {
		return revisions, nil
	}

	sort.SliceStable(revisions, func(i, j int) bool {
		if revisions[i].Revision == revisions[j].Revision {
			if revisions[i].CreationTimestamp.Equal(&revisions[j].CreationTimestamp) {
				return revisions[i].Name < revisions[j].Name
			}
			return revisions[i].CreationTimestamp.Before(&revisions[j].CreationTimestamp)
		}
		return revisions[i].Revision < revisions[j].Revision
	})

	for i, revision := range revisions {
		if i >= exceedNum {
			break
		}

		if err := client.Delete(ctx, revision); err != nil {
			return revisions, err
		}
	}
	cleanedRevisions := revisions[exceedNum:]

	return cleanedRevisions, nil
}

func NewRevision(ctx context.Context, client client.Client,
	rbg *workloadsv1alpha2.RoleBasedGroup, currentRevision *appsv1.ControllerRevision) (*appsv1.ControllerRevision, error) {
	revision := int64(1)
	if currentRevision != nil {
		revision = currentRevision.Revision + 1
	}

	rawPatch, err := getRBGPatch(rbg)
	if err != nil {
		return nil, err
	}

	cr := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: rbg.Namespace,
			Labels: map[string]string{
				constants.GroupNameLabelKey: rbg.Name,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(rbg, rbg.GroupVersionKind()),
			},
		},
		Data: runtime.RawExtension{
			Raw: rawPatch,
		},
		Revision: revision,
	}

	rgbHash, err := hashRevision(cr)
	if err != nil {
		return nil, err
	}
	cr.Labels[constants.GroupRevisionLabelKey] = rgbHash
	cr.Name = revisionName(rbg.Name, rgbHash, revision)
	return cr, nil
}

// revisionName returns the Name for a ControllerRevision in the form prefix-hash-revisionnumber. If the length
// of prefix is greater than 220 bytes, it is truncated to allow for a name that is no larger than 253 bytes.
// revision-number allows us to avoid collisions if the created prefix-hash already exists in the history,
// since revision will be unique.
func revisionName(prefix string, hash string, revisionNumber int64) string {
	if len(prefix) > 220 {
		prefix = prefix[:220]
	}

	return fmt.Sprintf("%s-%s-%v", prefix, hash, revisionNumber)
}

func GetRolesRevisionHash(revision *appsv1.ControllerRevision) (map[string]string, error) {
	hashes, roleErrs, err := rolesHash(revision, false)
	if err != nil {
		return nil, err
	}
	return hashes, joinRoleErrors(roleErrs)
}

// GetRolesTemplateHash returns each role's hash with its rollout strategy left out. The revision
// hash covers the whole role, so a strategy-only edit moves it even though the generated child
// template does not change; this hash is what tells the two apart.
func GetRolesTemplateHash(revision *appsv1.ControllerRevision) (map[string]string, error) {
	hashes, roleErrs, err := GetRolesTemplateHashPerRole(revision)
	if err != nil {
		return nil, err
	}
	return hashes, joinRoleErrors(roleErrs)
}

// GetRolesTemplateHashPerRole returns the projected hashes together with the roles whose template
// could not be resolved, keyed by role name. A role the projection cannot resolve - an unmergeable
// component patch, for example - is not the group's problem: the renderer applies the same patch to
// the same template and fails that role on its own, so callers can carry on with the roles that did
// resolve instead of failing the whole group.
func GetRolesTemplateHashPerRole(revision *appsv1.ControllerRevision) (map[string]string, map[string]error, error) {
	return rolesHash(revision, true)
}

// joinRoleErrors folds the per-role failures into one error in role-name order, so a caller that
// treats the projection as all-or-nothing reports the same failure the same way each time.
func joinRoleErrors(roleErrs map[string]error) error {
	if len(roleErrs) == 0 {
		return nil
	}
	names := make([]string, 0, len(roleErrs))
	for name := range roleErrs {
		names = append(names, name)
	}
	sort.Strings(names)
	errs := make([]error, 0, len(names))
	for _, name := range names {
		errs = append(errs, fmt.Errorf("role %q: %w", name, roleErrs[name]))
	}
	return stderrors.Join(errs...)
}

func rolesHash(revision *appsv1.ControllerRevision, withoutStrategy bool) (map[string]string, map[string]error, error) {
	result := make(map[string]string)
	roleErrs := make(map[string]error)

	if len(revision.Data.Raw) == 0 {
		return result, roleErrs, nil
	}

	var obj map[string]interface{}
	if err := json.Unmarshal(revision.Data.Raw, &obj); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal ControllerRevision data: %w", err)
	}

	spec, ok := obj["spec"].(map[string]interface{})
	if !ok {
		return nil, nil, fmt.Errorf("spec not found or wrong type")
	}

	roles, ok := spec["roles"].([]interface{})
	if !ok {
		return nil, nil, fmt.Errorf("roles not found or wrong type")
	}

	templateLookup, err := roleTemplateLookup(spec)
	if err != nil {
		return nil, nil, err
	}

	for _, r := range roles {
		roleMap, ok := r.(map[string]interface{})
		if !ok {
			return nil, nil, fmt.Errorf("invalid role structure")
		}
		nameVal, ok := roleMap["name"].(string)
		if !ok || nameVal == "" {
			if roleMap["$patch"] == replacePatchDirective {
				continue
			}
			return nil, nil, fmt.Errorf("role missing name field")
		}

		var patch interface{}
		var inlineTemplate []byte
		var componentPatches map[string]interface{}
		isLeaderWorker := false
		templateName := ""
		if withoutStrategy {
			// Fields that render outside roleInstanceTemplate do not create a child revision, so
			// they must not move the template hash either.
			stripFieldsOutsideRoleTemplate(roleMap)
			// The projection hashes the template the role actually renders, so the raw patch leaves
			// the role JSON: a patch that repeats what the shared template already renders must not
			// move the projection. The persisted role hash keeps it, which is what the child's
			// revision label was built from in every earlier release.
			ref := patternTemplateRef(roleMap)
			patch = ref["patch"]
			if name, ok := ref["name"].(string); ok {
				templateName = name
			}
			// The template body leaves the role JSON in both forms, so the projection hashes it once,
			// below, whichever way the role carries it. An inline template and a reference that
			// resolves to the same template render the same child, so a group switched from one form
			// to the other has not changed what the child runs and must not lose the progress its
			// children already made. The persisted role hash keeps the form itself, which is what
			// earlier releases wrote.
			inlineTemplate, err = stripInlineTemplate(roleMap)
			if err != nil {
				roleErrs[nameVal] = err
				continue
			}
			// The reference is a lookup key, not something the child renders: renaming a shared
			// roleTemplate and updating its references leaves the resolved template identical, so the
			// name must not move the projection either. The persisted role hash keeps it.
			stripTemplateRef(roleMap)
			// The component patches are resolved into the templates hashed below, so the raw patches
			// leave the projected role JSON for the same reason the reference patch does: a patch that
			// repeats what the base template already renders must not move the projection. The
			// persisted role hash keeps them, which is what the child's revision label was built from.
			componentPatches, isLeaderWorker = takeComponentPatches(roleMap)
		}

		roleBytes, err := json.Marshal(roleMap)
		if err != nil {
			roleErrs[nameVal] = fmt.Errorf("failed to marshal role: %w", err)
			continue
		}

		hf := fnv.New32a()
		if len(roleBytes) > 0 {
			hf.Write(roleBytes)
		}

		templateBytes, err := referencedTemplateBytes(roleMap, templateLookup, patch, templateName, withoutStrategy)
		if err != nil {
			roleErrs[nameVal] = err
			continue
		}
		if len(templateBytes) == 0 {
			templateBytes = inlineTemplate
		}
		if len(templateBytes) > 0 {
			components, hasComponents, err := componentTemplateBytes(componentPatches, isLeaderWorker, templateBytes, withoutStrategy)
			if err != nil {
				roleErrs[nameVal] = err
				continue
			}
			if hasComponents {
				for _, component := range components {
					hf.Write(component)
				}
			} else {
				hf.Write(templateBytes)
			}
		}

		result[nameVal] = rand.SafeEncodeString(fmt.Sprint(hf.Sum32()))
	}

	return result, roleErrs, nil
}

// roleTemplateLookup indexes the revision's roleTemplates by name, skipping the replace directives
// that carry no template of their own.
func roleTemplateLookup(spec map[string]interface{}) (map[string]map[string]interface{}, error) {
	lookup := make(map[string]map[string]interface{})
	rawTemplates, ok := spec["roleTemplates"]
	if !ok {
		return lookup, nil
	}

	templateSlice, ok := rawTemplates.([]interface{})
	if !ok {
		return nil, fmt.Errorf("roleTemplates not found or wrong type")
	}

	for _, t := range templateSlice {
		templateMap, ok := t.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("invalid roleTemplate structure")
		}
		if patch, ok := templateMap["$patch"].(string); ok && patch == replacePatchDirective {
			continue
		}

		nameVal, ok := templateMap["name"].(string)
		if !ok || nameVal == "" {
			return nil, fmt.Errorf("roleTemplate missing name field")
		}
		lookup[nameVal] = templateMap
	}

	return lookup, nil
}

// stripFieldsOutsideRoleTemplate drops the role fields that render outside the child's
// roleInstanceTemplate, so they cannot move the projected template hash: a strategy, readiness,
// label or adapter edit creates no new child revision, and reading it as a template change would
// reset the role's observed progress.
func stripFieldsOutsideRoleTemplate(roleMap map[string]interface{}) {
	for _, field := range []string{
		"rolloutStrategy",
		"minReadySeconds",
		"podManagementPolicy",
		"labels",
		"scalingAdapter",
		// A role's discovery dependencies and service ports are rendered outside the child template
		// as well, so editing them creates no new child revision.
		"dependencies",
		"servicePorts",
	} {
		delete(roleMap, field)
	}
	stripAnnotationsOutsideRoleTemplate(roleMap)
}

// stripAnnotationsOutsideRoleTemplate keeps only the role annotation keys the renderer reads: role
// annotations are written to the child's metadata, so an arbitrary one does not change what the
// child renders, and keeping it would let an annotation-only edit reset the role's progress.
func stripAnnotationsOutsideRoleTemplate(roleMap map[string]interface{}) {
	raw, present := roleMap["annotations"]
	if !present {
		return
	}

	fields, isMap := raw.(map[string]interface{})
	if !isMap {
		// A null or non-object value carries nothing the renderer reads.
		delete(roleMap, "annotations")
		return
	}

	// Only the keys that change what the child renders are kept. The inplace-scheduling and
	// instance-gang annotations are written to the child's metadata and read by the planner, not
	// rendered into the roleInstanceTemplate: a stateless child's revision covers only that
	// template, so keeping either one lets a purely metadata edit move the projected hash, reset a
	// partially updated role's progress to zero and roll an already updated instance back.
	kept := make(map[string]interface{}, 2)
	for _, key := range []string{
		constants.RoleInstancePatternKey,
		constants.ExcludedOrdinalsAnnotationKey,
	} {
		if value, found := fields[key]; found {
			kept[key] = value
		}
	}
	if len(kept) == 0 {
		delete(roleMap, "annotations")
		return
	}
	roleMap["annotations"] = kept
}

// referencedTemplateBytes returns the template body the role points at through its pattern's
// templateRef, or nil when the role uses no template reference.
func referencedTemplateBytes(
	roleMap map[string]interface{},
	templateLookup map[string]map[string]interface{},
	patch interface{},
	name string,
	resolvePatch bool,
) ([]byte, error) {
	templateName := name
	if templateName == "" {
		ref := patternTemplateRef(roleMap)
		if ref == nil {
			return nil, nil
		}
		templateName, _ = ref["name"].(string)
	}
	if templateName == "" {
		return nil, nil
	}

	template, found := templateLookup[templateName]
	if !found {
		return nil, fmt.Errorf("role references unknown roleTemplate %q", templateName)
	}

	templateSpec, ok := template["template"]
	if !ok {
		return nil, nil
	}

	templateBytes, err := json.Marshal(templateSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal roleTemplate %q: %w", templateName, err)
	}

	// The role's own patch decides what the child actually renders, so the projection has to hash
	// the resolved template: a role that overrides the shared template's image does not change what
	// it renders when that shared image is edited, and hashing the raw template would read the edit
	// as a template change and reset the role's progress. The persisted role hash still covers the
	// patch itself, which is what the child's revision label is built from.
	if resolvePatch && patch != nil {
		patchBytes, err := json.Marshal(patch)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal roleTemplate patch %q: %w", templateName, err)
		}
		merged, err := strategicpatch.StrategicMergePatch(templateBytes, patchBytes, corev1.PodTemplateSpec{})
		if err != nil {
			// A patch the merge cannot apply is not something to hash past: the renderer applies the
			// same patch to the same template and fails the role for the same reason, so a projection
			// that fell back to the unpatched body would report two different unmergeable patches as
			// the same template and credit progress the child never made.
			return nil, fmt.Errorf("failed to apply roleTemplate patch %q: %w", templateName, err)
		}
		return merged, nil
	}

	return templateBytes, nil
}

// componentTemplateBytes returns the effective leader and worker templates of a leader-worker role:
// the base template with each component's own patch applied, in that order, for both components
// whether or not they carry a patch. A role with another pattern returns false so the base template
// is hashed once.
//
// The projection has to hash what each component renders for the same reason it resolves a
// templateRef patch: when both component patches override a field, editing the shared base leaves
// every rendered template identical, and hashing the base alone would read that edit as a template
// change, reset the role's progress and hand a partially updated role a partition that rolls
// instances back. The patches themselves stay in the role JSON, so editing one still moves the
// projection.
func componentTemplateBytes(
	patches map[string]interface{}, isLeaderWorker bool, base []byte, resolve bool,
) ([][]byte, bool, error) {
	if !resolve || !isLeaderWorker {
		return nil, false, nil
	}
	keys := []string{"leaderTemplatePatch", "workerTemplatePatch"}
	components := make([][]byte, 0, len(keys))
	for _, key := range keys {
		raw := patches[key]
		if raw == nil {
			components = append(components, base)
			continue
		}
		patchBytes, err := json.Marshal(raw)
		if err != nil {
			return nil, false, fmt.Errorf("failed to marshal %s: %w", key, err)
		}
		merged, err := strategicpatch.StrategicMergePatch(base, patchBytes, corev1.PodTemplateSpec{})
		if err != nil {
			// The renderer applies the same patch to the same base and fails the role for the same
			// reason, so hashing past it would credit progress the child never made.
			return nil, false, fmt.Errorf("failed to apply %s: %w", key, err)
		}
		components = append(components, merged)
	}
	return components, true, nil
}

// takeComponentPatches removes a leader-worker role's raw component patches from the role JSON and
// returns them. The
// projection hashes the effective leader and worker templates instead, so keeping the patches would
// let a patch that repeats what the base template already renders move the projection, which resets
// a partially updated role's credited progress and can roll an instance back.
func takeComponentPatches(roleMap map[string]interface{}) (map[string]interface{}, bool) {
	pattern, ok := roleMap["leaderWorkerPattern"].(map[string]interface{})
	if !ok {
		return nil, false
	}
	patches := make(map[string]interface{}, 2)
	for _, key := range []string{"leaderTemplatePatch", "workerTemplatePatch"} {
		if raw, found := pattern[key]; found && raw != nil {
			patches[key] = raw
		}
		delete(pattern, key)
	}
	return patches, true
}

// stripTemplateRef removes the template reference from the role's pattern. The projection hashes the
// resolved template instead, so the raw patch and the lookup name only add differences the rendered
// workload does not have, and leaving an empty reference behind would keep the two forms apart.
func stripTemplateRef(roleMap map[string]interface{}) {
	for _, pattern := range []string{"standalonePattern", "leaderWorkerPattern"} {
		patternMap, ok := roleMap[pattern].(map[string]interface{})
		if !ok {
			continue
		}
		delete(patternMap, "templateRef")
	}
}

// stripInlineTemplate removes the inline template body from the role's pattern and returns its bytes,
// so the projection hashes the rendered template once for both ways a role can carry one.
func stripInlineTemplate(roleMap map[string]interface{}) ([]byte, error) {
	for _, pattern := range []string{"standalonePattern", "leaderWorkerPattern"} {
		patternMap, ok := roleMap[pattern].(map[string]interface{})
		if !ok {
			continue
		}
		raw, found := patternMap["template"]
		if !found {
			continue
		}
		delete(patternMap, "template")
		body, err := json.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal inline role template: %w", err)
		}
		return body, nil
	}
	return nil, nil
}

// patternTemplateRef returns the templateRef of whichever inline pattern the role uses.
func patternTemplateRef(roleMap map[string]interface{}) map[string]interface{} {
	if sp, ok := roleMap["standalonePattern"].(map[string]interface{}); ok {
		if ref, ok := sp["templateRef"].(map[string]interface{}); ok {
			return ref
		}
	}
	if lw, ok := roleMap["leaderWorkerPattern"].(map[string]interface{}); ok {
		if ref, ok := lw["templateRef"].(map[string]interface{}); ok {
			return ref
		}
	}
	return nil
}

// AddGroupAnnotationsToRoleHashes folds the group annotations that change generated Pod templates
// into every role hash, so a metadata-only change still moves the workloads to a new revision.
// Without such annotations the hashes are left unchanged.
func AddGroupAnnotationsToRoleHashes(rbg *workloadsv1alpha2.RoleBasedGroup, hashes map[string]string) {
	var inputs []byte
	if topologyKey, found := rbg.GetExclusiveKey(); found {
		inputs = fmt.Appendf(inputs, "%s=%s\x00", constants.GroupExclusiveTopologyKey, topologyKey)
	}
	// The gang annotation is only honored as "true" and only as a fallback, so absent and any
	// other value build the same Pods.
	if rbg.Annotations[constants.GangSchedulingAnnotationKey] == "true" {
		inputs = fmt.Appendf(inputs, "%s=true\x00", constants.GangSchedulingAnnotationKey)
	}
	if len(inputs) == 0 {
		return
	}
	for role, roleHash := range hashes {
		hf := fnv.New32a()
		hf.Write([]byte(roleHash))
		hf.Write([]byte{0})
		hf.Write(inputs)
		hashes[role] = rand.SafeEncodeString(fmt.Sprint(hf.Sum32()))
	}
}

// getRBGPatch returns a strategic merge patch that can be applied to restore a RoleBasedGroup to a
// previous version.
// Note: This approach creates a copy of the original RBG object before performing the serialization.
// In the serialized output, the replica count for each role will be set to the default value of 1.
func getRBGPatch(rbg *workloadsv1alpha2.RoleBasedGroup) ([]byte, error) {
	clone := rbg.DeepCopy()
	for i := range clone.Spec.Roles {
		clone.Spec.Roles[i].Replicas = nil
		delete(clone.Spec.Roles[i].Annotations, constants.ExcludedOrdinalsAnnotationKey)
		delete(clone.Spec.Roles[i].Annotations, constants.CommittedSkipOrdinalsAnnotationKey)
		if len(clone.Spec.Roles[i].Annotations) == 0 {
			clone.Spec.Roles[i].Annotations = nil
		}
	}

	str := &bytes.Buffer{}
	err := unstructured.UnstructuredJSONScheme.Encode(clone, str)
	if err != nil {
		return nil, err
	}
	var raw map[string]interface{}
	err = json.Unmarshal(str.Bytes(), &raw)
	if err != nil {
		return nil, err
	}

	objCopy := make(map[string]interface{})
	specCopy := make(map[string]interface{})
	spec := raw["spec"].(map[string]interface{})
	roles := spec["roles"].([]interface{})
	rolesPatch := make([]interface{}, 0, 1+len(roles))
	rolesPatch = append(rolesPatch, map[string]interface{}{"$patch": replacePatchDirective})
	rolesPatch = append(rolesPatch, roles...)

	specCopy["roles"] = rolesPatch

	roleTemplatesPatch := []interface{}{
		map[string]interface{}{"$patch": replacePatchDirective},
	}
	if roleTemplates, ok := spec["roleTemplates"].([]interface{}); ok {
		roleTemplatesPatch = append(roleTemplatesPatch, roleTemplates...)
	}
	specCopy["roleTemplates"] = roleTemplatesPatch

	objCopy["spec"] = specCopy

	return json.Marshal(objCopy)
}

// hashRevision hashes the contents of revision's Data using FNV hashing.
// The returned hash will be a safe encoded string to avoid bad words.
func hashRevision(revision *appsv1.ControllerRevision) (string, error) {
	hf := fnv.New32a()
	if len(revision.Data.Raw) > 0 {
		hf.Write(revision.Data.Raw)
	}
	if revision.Data.Object != nil {
		// hashutil.DeepHashObject(hf, revision.Data.Object)
		if err := deepHashObject(hf, revision.Data.Object); err != nil {
			return "", err
		}
	}
	return rand.SafeEncodeString(fmt.Sprint(hf.Sum32())), nil
}

func deepHashObject(hasher hash.Hash, objectToWrite interface{}) error {
	hasher.Reset()
	printer := spew.ConfigState{
		Indent:         " ",
		SortKeys:       true,
		DisableMethods: true,
		SpewKeys:       true,
	}
	_, err := printer.Fprintf(hasher, "%#v", objectToWrite)
	return err
}
