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

package reconciler

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	coreapplyv1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/kubernetes/pkg/api/legacyscheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/discovery"
	"sigs.k8s.io/rbgs/pkg/scheduler"
	"sigs.k8s.io/rbgs/pkg/scheduler/common"
	"sigs.k8s.io/rbgs/pkg/utils"
)

const (
	configInjector    = "config"
	commonEnvInjector = "common_env"
	lwpEnvInjector    = "lwp_env"
)

type PodReconciler struct {
	scheme        *runtime.Scheme
	client        client.Client
	injectObjects []string
	gangScheduler scheduler.GangScheduler
	recorder      record.EventRecorder
	// engineRuntimePlan is the role-level resolver output; engineRuntimePosition
	// names which template this reconciler renders ("leader", "worker", a
	// component name, or the role's own name under standalonePattern). Both
	// are set together; a nil plan means the role renders no engine runtimes.
	engineRuntimePosition string
	engineRuntimePlan     *discovery.EngineRuntimePlan
	// engineRuntimePositionGate arms the pattern-vocabulary check below. The
	// KEP scopes it to the RoleInstanceSet path; the deprecated LWS and
	// Deployment/StatefulSet renders keep main's behavior — an unmatched
	// position silently skips the plan's content for that template, as it
	// always did.
	engineRuntimePositionGate bool
}

func NewPodReconciler(scheme *runtime.Scheme, client client.Client) *PodReconciler {
	return &PodReconciler{
		scheme: scheme,
		client: client,
	}
}

func (r *PodReconciler) SetInjectors(injectObjects []string) {
	r.injectObjects = injectObjects
}

// SetGangScheduler configures the GangScheduler used to inject gang-scheduling
// labels/annotations into pod templates.
func (r *PodReconciler) SetGangScheduler(m scheduler.GangScheduler) {
	r.gangScheduler = m
}

// SetRecorder configures the event recorder used to emit render-time warning
// events (engine runtime render failures). Nil means no events.
func (r *PodReconciler) SetRecorder(recorder record.EventRecorder) {
	r.recorder = recorder
}

// SetEngineRuntimePlan wires the per-role resolver output for the one
// position's template this reconciler renders. Call it before
// ConstructPodTemplateSpecApplyConfiguration.
func (r *PodReconciler) SetEngineRuntimePlan(position string, plan *discovery.EngineRuntimePlan) {
	r.engineRuntimePosition = position
	r.engineRuntimePlan = plan
}

// EnableEngineRuntimePositionGate arms the position-vocabulary check, the
// RoleInstanceSet-path gate of KEP-531; deprecated render paths leave it off.
func (r *PodReconciler) EnableEngineRuntimePositionGate() {
	r.engineRuntimePositionGate = true
}

// failRender records a KEP-531 render failure the one way the contract
// allows: a ReasonEngineRuntimeRenderFailed warning event on the RBG plus a
// RenderError return, so the reconciler surfaces render outcomes as events,
// never as status conditions (a condition is future work).
func (r *PodReconciler) failRender(rbg *workloadsv1alpha2.RoleBasedGroup, err error) error {
	if r.recorder != nil {
		r.recorder.Event(rbg, corev1.EventTypeWarning, discovery.ReasonEngineRuntimeRenderFailed,
			fmt.Sprintf("engine runtime render failed: %s", err.Error()))
	}
	return discovery.NewRenderError(err)
}

// nolint:gocyclo
func (r *PodReconciler) ConstructPodTemplateSpecApplyConfiguration(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	podLabels map[string]string,
	podTmpls ...corev1.PodTemplateSpec,
) (*coreapplyv1.PodTemplateSpecApplyConfiguration, error) {
	var podTemplateSpec corev1.PodTemplateSpec
	if len(podTmpls) > 0 {
		podTemplateSpec = podTmpls[0]
	} else {
		// KEP-8: Resolve role template using shared helper (supports both templateRef and inline template)
		resolvedTemplate, err := role.GetResolvedTemplate(rbg)
		if err != nil {
			return nil, err
		}
		podTemplateSpec = resolvedTemplate
	}
	podAnnotations := podTemplateSpec.Annotations
	if podAnnotations == nil {
		podAnnotations = make(map[string]string)
	}
	var roleContainerNames, roleInitContainerNames map[string]struct{}
	// inject objects
	injector := discovery.NewDefaultInjector(r.scheme, r.client)
	if r.injectObjects == nil {
		r.injectObjects = []string{configInjector, commonEnvInjector}
	}
	if utils.ContainsString(r.injectObjects, configInjector) {
		if err := injector.InjectConfig(ctx, &podTemplateSpec, rbg, role); err != nil {
			return nil, fmt.Errorf("failed to inject config: %w", err)
		}
	}
	if r.engineRuntimePlan != nil {
		if r.engineRuntimePosition == "" {
			return nil, fmt.Errorf("engine runtime plan is set but the template's position is not")
		}
		if r.engineRuntimePositionGate && !r.engineRuntimePlan.HasPosition(r.engineRuntimePosition) {
			// The resolver keys the plan by the role pattern's position
			// vocabulary; a position outside it means the role's pattern and
			// the rendered workload type do not match. Rendering would
			// silently drop all engine runtime content — fail loudly instead.
			err := fmt.Errorf(
				"engine runtime position %q is not defined by role %q's pattern (its positions are %v): "+
					"the pattern and the rendered workload type do not match, and rendering would "+
					"silently drop the role's engine runtime content",
				r.engineRuntimePosition, role.Name, r.engineRuntimePlan.Vocabulary,
			)
			return nil, r.failRender(rbg, err)
		}
		// The role-declared container and init-container names, captured
		// before the fragment pass, are the role-owned half of the D8
		// targeting boundary for both patch passes: a role-declared name
		// always resolves to the role-owned container, and the second half
		// is the reference's own profile declarations. Role content flowing
		// into a profile-declared container is the role author's explicit
		// decision (KEP-531 D9) — no one-way guard exists.
		roleContainerNames = make(map[string]struct{}, len(podTemplateSpec.Spec.Containers))
		for _, c := range podTemplateSpec.Spec.Containers {
			roleContainerNames[c.Name] = struct{}{}
		}
		roleInitContainerNames = make(map[string]struct{}, len(podTemplateSpec.Spec.InitContainers))
		for _, c := range podTemplateSpec.Spec.InitContainers {
			roleInitContainerNames[c.Name] = struct{}{}
		}
		// The fragment pass runs stages 1 and 2 interleaved per reference
		// (pod-level append, then that reference's legacy containers
		// env/args merge — main's behavior verbatim, including the plain
		// append with no conflict check). A cross-profile container or
		// volume name collision skips the later profile's entry and emits
		// an EngineRuntimeNameCollision warning (KEP-531 Duplicate
		// Delivery).
		if err := discovery.InjectEngineRuntimeFragments(
			ctx, &podTemplateSpec,
			r.engineRuntimePlan.FragmentsFor(r.engineRuntimePosition),
			r.engineRuntimePlan.RoleName,
			r.recorder, rbg,
		); err != nil {
			return nil, r.failRender(rbg, fmt.Errorf("failed to inject engine runtime fragments: %w", err))
		}
	}
	if utils.ContainsString(r.injectObjects, commonEnvInjector) {
		if err := injector.InjectEnv(ctx, &podTemplateSpec, rbg, role); err != nil {
			return nil, fmt.Errorf("failed to inject env vars: %w", err)
		}
	}
	if utils.ContainsString(r.injectObjects, lwpEnvInjector) {
		if err := injector.InjectLeaderWorkerSetEnv(ctx, &podTemplateSpec, rbg, role); err != nil {
			return nil, fmt.Errorf("failed to inject env vars: %w", err)
		}
	}
	if r.engineRuntimePlan != nil {
		// KEP-531 render pipeline: the patch passes run after the full
		// built-in injector chain, so a patch-appended env entry is never
		// dropped or reordered by the built-in env dedup, and the patch
		// duplicate-name check also sees the built-in RBG_* entries.
		// The pass also records which containers took a positional
		// (numeric-index) insert on the command root — the profile-side
		// half of the D10 wrap-shadowing report.
		profilePositionalInserts, err := discovery.ApplyEngineRuntimePatches(
			ctx, &podTemplateSpec, roleContainerNames, roleInitContainerNames,
			r.engineRuntimePlan.RoleName,
			r.engineRuntimePlan.PatchApplications[r.engineRuntimePosition],
			r.engineRuntimePlan, r.recorder, rbg,
		)
		if err != nil {
			return nil, r.failRender(rbg, fmt.Errorf("failed to apply engine runtime patches: %w", err))
		}
		// KEP-531 application order: the role-side extraPatches pass
		// applies last — what the role writes lands where it is written.
		// Its report names the containers where the role's positional
		// inserts landed ahead of the profile-side pass's.
		shadowed, err := discovery.ApplyRoleEngineRuntimePatches(
			ctx, &podTemplateSpec, roleContainerNames, roleInitContainerNames,
			r.engineRuntimePlan.RolePatchApplications[r.engineRuntimePosition],
			r.engineRuntimePlan.RoleName,
			profilePositionalInserts,
			r.recorder, rbg,
		)
		if err != nil {
			return nil, r.failRender(rbg, fmt.Errorf("failed to apply role engine runtime patches: %w", err))
		}
		// KEP-531 D10, second clause: a role-side positional insert landing
		// ahead of a profile-side one on the same container's command root
		// shadows it — the role-side pass runs last, so its insert lands at
		// the written index and shifts profile-side content at or after it.
		// The render succeeded; the warning event exists so the shadowing
		// is never silent, naming the container(s) for the role author to
		// review.
		if len(shadowed) > 0 && r.recorder != nil {
			r.emitWrapShadowedWarning(rbg, role.Name, shadowed)
		}
	}

	// Set Exclusive topology
	var extraLabels map[string]string
	if topologyKey, found := rbg.GetExclusiveKey(); found {
		if podAnnotations[constants.DisableExclusiveKeyAnnotationKey] == "" {
			uniqueKey := rbg.GenGroupUniqueKey()
			value, hasGroupUID := podLabels[constants.GroupUIDLabelKey]
			if hasGroupUID && value != uniqueKey {
				return nil, fmt.Errorf("exclusive topology for role %q: workload selector %s=%q conflicts with group identity %q",
					role.Name, constants.GroupUIDLabelKey, value, uniqueKey)
			}
			if !hasGroupUID {
				extraLabels = map[string]string{constants.GroupUIDLabelKey: uniqueKey}
			}
			podAnnotations[constants.GroupExclusiveTopologyKey] = topologyKey
			err := setExclusiveAffinities(
				&podTemplateSpec, uniqueKey, topologyKey, constants.GroupUIDLabelKey,
			)
			if err != nil {
				return nil, err
			}
		}
	}

	// construct pod template spec configuration
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&podTemplateSpec)
	if err != nil {
		return nil, err
	}
	var podTemplateApplyConfiguration *coreapplyv1.PodTemplateSpecApplyConfiguration
	err = runtime.DefaultUnstructuredConverter.FromUnstructured(obj, &podTemplateApplyConfiguration)
	if err != nil {
		return nil, err
	}

	// Inject gang-scheduling labels/annotations if a GangScheduler is configured.
	if r.gangScheduler != nil {
		gangStrategy, err := common.GetGangStrategy(ctx, r.client, rbg)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve gang scheduling strategy: %w", err)
		}
		r.gangScheduler.InjectPodSchedulingFields(rbg, role, gangStrategy, podTemplateApplyConfiguration)
	}

	podTemplateApplyConfiguration.WithLabels(podLabels).WithLabels(extraLabels).WithAnnotations(podAnnotations)
	return podTemplateApplyConfiguration, nil
}

// emitWrapShadowedWarning emits the KEP-531 D10 second-clause event: a
// role-side positional insert landing ahead of a profile-side one on the same
// container's command root shadows it — the role-side pass runs last, so its
// insert lands at the written index and shifts profile-side content at or
// after it. The render succeeded; the warning exists so the shadowing is
// never silent, naming the container(s) for the role author to review.
func (r *PodReconciler) emitWrapShadowedWarning(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleName string,
	shadowed map[string]struct{},
) {
	names := make([]string, 0, len(shadowed))
	for name := range shadowed {
		names = append(names, name)
	}
	sort.Strings(names)
	r.recorder.Event(rbg, corev1.EventTypeWarning, discovery.ReasonEngineRuntimeWrapShadowed,
		fmt.Sprintf(
			"role %q: role-side command inserts landed ahead of profile-side ones on container(s) %s; "+
				"the render succeeded, but the role-side patch pass runs last (KEP-531 D10), so its index "+
				"insert shifts profile-side content at or after it — verify the profile's command wrap "+
				"still lands as intended",
			roleName, strings.Join(names, ", ")))
}

func podTemplateSpecEqual(template1, template2 corev1.PodTemplateSpec) (bool, error) {
	if equal, err := objectMetaEqual(template1.ObjectMeta, template2.ObjectMeta, constants.ManagedLabelKey); !equal {
		return false, fmt.Errorf("objectMeta not equal: %s", err.Error())
	}

	// The generated affinity can change without changing the role revision.
	if template2.Annotations[constants.GroupExclusiveTopologyKey] != "" &&
		!apiequality.Semantic.DeepEqual(template1.Spec.Affinity, template2.Spec.Affinity) {
		return false, fmt.Errorf("podTemplate affinity not equal")
	}

	if equal, err := podSpecEqual(template1.Spec, template2.Spec); !equal {
		return false, fmt.Errorf("spec not equal: %s", err.Error())
	}

	return true, nil
}

// SetExclusiveAffinities set the pod affinity/anti-affinity
func setExclusiveAffinities(pod *corev1.PodTemplateSpec,
	uniqueKey string,
	topologyKey string,
	podAffinityKey string) error {
	if len(topologyKey) == 0 {
		return fmt.Errorf("topology key can't be nil")
	}
	if ExclusiveAffinityApplied(*pod, topologyKey) {
		return nil
	}
	if pod.Spec.Affinity == nil {
		pod.Spec.Affinity = &corev1.Affinity{}
	}
	if pod.Spec.Affinity.PodAffinity == nil {
		pod.Spec.Affinity.PodAffinity = &corev1.PodAffinity{}
	}
	if pod.Spec.Affinity.PodAntiAffinity == nil {
		pod.Spec.Affinity.PodAntiAffinity = &corev1.PodAntiAffinity{}
	}

	// Pod affinity ensures the pods of this set land on the same topology domain.
	pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution =
		append(
			pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
			corev1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{
						{
							Key:      podAffinityKey,
							Operator: metav1.LabelSelectorOpIn,
							Values:   []string{uniqueKey},
						},
					},
				},
				TopologyKey: topologyKey,
			},
		)
	// Pod anti-affinity ensures exclusively this set lands on the topology, preventing multiple sets per topology domain.
	pod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution =
		append(
			pod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
			corev1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{
						{
							Key:      podAffinityKey,
							Operator: metav1.LabelSelectorOpExists,
						},
						{
							Key:      podAffinityKey,
							Operator: metav1.LabelSelectorOpNotIn,
							Values:   []string{uniqueKey},
						},
					},
				},
				TopologyKey: topologyKey,
			},
		)
	return nil
}

// ExclusiveAffinityApplied reports whether a rendered pod template already carries the exclusive
// topology affinity for the given key. A child rendered by a release that did not fold the group
// annotations into its role hash carries the undecorated hash, and this is the evidence that the
// annotations in effect now were also in effect when the child was rendered.
func ExclusiveAffinityApplied(podTemplateSpec corev1.PodTemplateSpec, topologyKey string) bool {
	if podTemplateSpec.Spec.Affinity == nil ||
		podTemplateSpec.Spec.Affinity.PodAffinity == nil ||
		podTemplateSpec.Spec.Affinity.PodAntiAffinity == nil {
		return false
	}
	hasAffinity := false
	hasAntiAffinity := false
	for _, podAffinityTerm := range podTemplateSpec.
		Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
		if podAffinityTerm.TopologyKey == topologyKey {
			hasAffinity = true
		}
	}
	for _, term := range podTemplateSpec.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
		if term.TopologyKey == topologyKey {
			hasAntiAffinity = true
		}
	}
	return hasAffinity && hasAntiAffinity
}

func objectMetaEqual(meta1, meta2 metav1.ObjectMeta, ignoredLabelKeys ...string) (bool, error) {
	meta1Copy := meta1.DeepCopy()
	meta2Copy := meta2.DeepCopy()

	meta1Copy.Labels = utils.FilterSystemLabels(meta1Copy.Labels, ignoredLabelKeys...)
	meta2Copy.Labels = utils.FilterSystemLabels(meta2Copy.Labels, ignoredLabelKeys...)
	if !mapsEqual(meta1Copy.Labels, meta2Copy.Labels) {
		return false, fmt.Errorf("label not equal, old [%s], new [%s]", meta1Copy.Labels, meta2Copy.Labels)
	}

	meta1Copy.Annotations = utils.FilterSystemAnnotations(meta1Copy.Annotations)
	meta2Copy.Annotations = utils.FilterSystemAnnotations(meta2Copy.Annotations)
	if !mapsEqual(meta1Copy.Annotations, meta2Copy.Annotations) {
		return false, fmt.Errorf(
			"annotation not equal, old [%s], new [%s]", meta1Copy.Annotations, meta2Copy.Annotations,
		)
	}
	return true, nil
}

func podSpecEqual(spec1, spec2 corev1.PodSpec) (bool, error) {
	// Compared explicitly because gang scheduling rewrites it: a role leaving the gang
	// must fall back to the default scheduler, and nothing else here would notice.
	// The desired spec leaves it empty when gang is off, while the live one has been
	// defaulted by the apiserver, so both sides need the default filled in.
	if defaultedSchedulerName(spec1.SchedulerName) != defaultedSchedulerName(spec2.SchedulerName) {
		return false, fmt.Errorf("podTemplate schedulerName not equal: %q vs %q",
			spec1.SchedulerName, spec2.SchedulerName)
	}

	if equal, err := containersEqual(spec1.InitContainers, spec2.InitContainers); !equal {
		return false, fmt.Errorf("podTemplate initContainers not equal: %s", err.Error())
	}

	if equal, err := containersEqual(spec1.Containers, spec2.Containers); !equal {
		return false, fmt.Errorf("podTemplate containers not equal: %s", err.Error())
	}

	if equal, err := volumesEqual(spec1.Volumes, spec2.Volumes); !equal {
		return false, fmt.Errorf("podTemplate volumes not equal: %s", err.Error())
	}

	return true, nil
}

func defaultedSchedulerName(name string) string {
	if name == "" {
		return corev1.DefaultSchedulerName
	}
	return name
}

func containersEqual(containers1, containers2 []corev1.Container) (bool, error) {
	if len(containers1) != len(containers2) {
		return false, fmt.Errorf("containers length not equal")
	}

	sortedContainers1 := sortContainers(containers1)
	sortedContainers2 := sortContainers(containers2)

	normalizeByApiServerDefaults := func(c corev1.Container) corev1.Container {
		// Deep-copy before defaulting: containersEqual may be called on live informer-cache
		// objects (e.g. from WorkloadPredicate), and legacyscheme.Scheme.Default mutates
		// nested maps, slices, and pointers (such as Resources.Requests, Ports, Probes, and
		// Env[].ValueFrom.FieldRef) in place.
		copied := *c.DeepCopy()
		copied.Env = utils.FilterSystemEnvs(copied.Env)
		p := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{copied}}}
		legacyscheme.Scheme.Default(p)
		return p.Spec.Containers[0]
	}

	for i := range sortedContainers1 {
		if equal := reflect.DeepEqual(normalizeByApiServerDefaults(sortedContainers1[i]),
			normalizeByApiServerDefaults(sortedContainers2[i])); !equal {
			return false, fmt.Errorf("container %s not equal", sortedContainers1[i].Name)
		}
	}
	return true, nil
}

func slicesEqualByName[T any](a, b []T, name func(T) string, itemType string) (bool, error) {
	if len(a) != len(b) {
		return false, fmt.Errorf("%s length not equal: %d vs %d", itemType, len(a), len(b))
	}
	cpyA := append([]T(nil), a...)
	cpyB := append([]T(nil), b...)

	sort.Slice(cpyA, func(i, j int) bool { return name(cpyA[i]) < name(cpyA[j]) })
	sort.Slice(cpyB, func(i, j int) bool { return name(cpyB[i]) < name(cpyB[j]) })

	for i := range cpyA {
		na := name(cpyA[i])
		nb := name(cpyB[i])
		if na != nb {
			return false, fmt.Errorf("%s name not equal at index %d: %q != %q", itemType, i, na, nb)
		}
	}
	return true, nil
}

func volumesEqual(vol1, vol2 []corev1.Volume) (bool, error) {
	return slicesEqualByName(vol1, vol2, func(v corev1.Volume) string { return v.Name }, "volume")
}

func sortContainers(containers []corev1.Container) []corev1.Container {
	sorted := make([]corev1.Container, len(containers))
	copy(sorted, containers)
	sort.Slice(
		sorted, func(i, j int) bool {
			return sorted[i].Name < sorted[j].Name
		},
	)
	return sorted
}

// mapsEqual compares two map[string]string.
// It returns true if both maps are nil or empty.
// Otherwise, it compares keys and values for equality.
func mapsEqual(map1, map2 map[string]string) bool {
	isMap1Empty := len(map1) == 0
	isMap2Empty := len(map2) == 0

	if isMap1Empty && isMap2Empty {
		return true
	}

	if isMap1Empty != isMap2Empty {
		return false
	}

	if len(map1) != len(map2) {
		return false
	}

	for k, v := range map1 {
		if val2, ok := map2[k]; !ok || val2 != v {
			return false
		}
	}

	return true
}

// applyStrategicMergePatch applies a strategic merge patch to a PodTemplateSpec.
// If the patch is nil or empty, returns the base template unchanged.
// This function is used by both RoleTemplates (KEP-8) and LeaderWorkerSet patches.
func applyStrategicMergePatch(base corev1.PodTemplateSpec, patch runtime.RawExtension) (corev1.PodTemplateSpec, error) {
	if len(patch.Raw) == 0 {
		return base, nil
	}

	baseBytes, err := json.Marshal(base)
	if err != nil {
		return corev1.PodTemplateSpec{}, fmt.Errorf("failed to marshal base template: %w", err)
	}

	mergedBytes, err := strategicpatch.StrategicMergePatch(baseBytes, patch.Raw, &corev1.PodTemplateSpec{})
	if err != nil {
		return corev1.PodTemplateSpec{}, fmt.Errorf("failed to merge patch: %w", err)
	}

	result := &corev1.PodTemplateSpec{}
	if err := json.Unmarshal(mergedBytes, result); err != nil {
		return corev1.PodTemplateSpec{}, fmt.Errorf("failed to unmarshal merged template: %w", err)
	}

	return *result, nil
}
