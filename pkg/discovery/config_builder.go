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

package discovery

import (
	"context"
	"fmt"
	"maps"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/ordinals"
	"sigs.k8s.io/rbgs/pkg/utils"

	"sigs.k8s.io/yaml"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

type ConfigBuilder struct {
	client        client.Client
	serviceReader client.Reader
	rbg           *workloadsv1alpha2.RoleBasedGroup
	role          *workloadsv1alpha2.RoleSpec
}

// WithServiceReader bypasses the group-label cache filter for legacy Service lookups.
func (b *ConfigBuilder) WithServiceReader(reader client.Reader) *ConfigBuilder {
	b.serviceReader = reader
	return b
}

func NewConfigBuilder(
	client client.Client,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
) *ConfigBuilder {
	return &ConfigBuilder{
		client: client,
		rbg:    rbg,
		role:   role,
	}
}

type ClusterConfig struct {
	Group GroupInfo `json:"group"`
	Roles RolesInfo `json:"roles"`
}

type GroupInfo struct {
	Name  string   `json:"name"`
	Size  int      `json:"size"`
	Roles []string `json:"roles"`
}

type RolesInfo map[string]RoleInstances

type RoleInstances struct {
	Size      int        `json:"size"`
	Instances []Instance `json:"instances"`
}

type Instance struct {
	Address string           `json:"address"`
	Ports   map[string]int32 `json:"ports,omitempty"` // Key: port name, Value: port number
}

// CompactConfig is the KEP-576 v1 discovery ConfigMap content. It replaces
// per-instance enumeration with membership, component, and address templates.
type CompactConfig struct {
	APIVersion string        `json:"apiVersion"`
	Group      string        `json:"group"`
	Roles      []CompactRole `json:"roles"`
}

type CompactRole struct {
	Name             string             `json:"name"`
	Members          int                `json:"members"`
	ExcludedOrdinals string             `json:"excludedOrdinals,omitempty"`
	Ports            map[string]int32   `json:"ports,omitempty"`
	Components       []CompactComponent `json:"components"`
}

type CompactComponent struct {
	Name   string `json:"name"`
	Size   int    `json:"size"`
	Offset int    `json:"offset,omitempty"`
	Base   string `json:"base"`
}

// LegacyPlan resolves DNS and membership once for the size guard and enumeration.
// It references the caller's role specs, which must stay unchanged until Build returns.
type LegacyPlan struct {
	group GroupInfo
	roles []roleDiscovery
}

type roleDiscovery struct {
	role         *workloadsv1alpha2.RoleSpec
	workloadName string
	serviceName  string
	members      int
	excluded     string
}

func (b *ConfigBuilder) resolveRole(ctx context.Context, role *workloadsv1alpha2.RoleSpec) (roleDiscovery, error) {
	set, err := utils.DiscoveryRoleInstanceSet(ctx, b.client, b.rbg, role)
	if err != nil {
		return roleDiscovery{}, err
	}
	service, err := utils.ResolveHeadlessServiceName(ctx, b.client, b.serviceReader, b.rbg, role, set)
	if err != nil {
		return roleDiscovery{}, fmt.Errorf("role %s: resolve compatible headless service: %w", role.Name, err)
	}
	members, excluded, err := b.memberSummary(role, set)
	if err != nil {
		return roleDiscovery{}, err
	}
	return roleDiscovery{
		role:         role,
		workloadName: b.rbg.GetWorkloadName(role),
		serviceName:  service,
		members:      members,
		excluded:     excluded,
	}, nil
}

// PrepareLegacy resolves each role once, before allocating any per-member data.
func (b *ConfigBuilder) PrepareLegacy(ctx context.Context) (*LegacyPlan, error) {
	plan := &LegacyPlan{
		group: GroupInfo{Name: b.rbg.Name, Size: len(b.rbg.Spec.Roles), Roles: b.getRoleNames()},
		roles: make([]roleDiscovery, len(b.rbg.Spec.Roles)),
	}
	for i := range b.rbg.Spec.Roles {
		resolved, err := b.resolveRole(ctx, &b.rbg.Spec.Roles[i])
		if err != nil {
			return nil, err
		}
		plan.roles[i] = resolved
	}
	return plan, nil
}

func (b *ConfigBuilder) Build(ctx context.Context) ([]byte, error) {
	plan, err := b.PrepareLegacy(ctx)
	if err != nil {
		return nil, err
	}
	return plan.Build()
}

// Build enumerates the roles previously resolved by PrepareLegacy.
func (p *LegacyPlan) Build() ([]byte, error) {
	roles, err := p.buildRolesInfo()
	if err != nil {
		return nil, err
	}
	return yaml.Marshal(ClusterConfig{Group: p.group, Roles: roles})
}

// BuildCompact serializes the KEP-576 v1 content. The controller must pass an
// RBG whose roles are already filtered to stateful RoleInstanceSet roles.
func (b *ConfigBuilder) BuildCompact(ctx context.Context) ([]byte, error) {
	roles := make([]CompactRole, 0, len(b.rbg.Spec.Roles))
	for i := range b.rbg.Spec.Roles {
		role := &b.rbg.Spec.Roles[i]
		if !workloadsv1alpha2.IsStatefulRole(role) {
			continue
		}
		compact, err := b.buildCompactRole(ctx, role)
		if err != nil {
			return nil, err
		}
		roles = append(roles, *compact)
	}

	return yaml.Marshal(CompactConfig{
		APIVersion: string(constants.DiscoveryConfigVersionV1),
		Group:      b.rbg.Name,
		Roles:      roles,
	})
}

func (b *ConfigBuilder) buildCompactRole(ctx context.Context, role *workloadsv1alpha2.RoleSpec) (*CompactRole, error) {
	resolved, err := b.resolveRole(ctx, role)
	if err != nil {
		return nil, err
	}
	components, err := compactComponents(resolved.workloadName, role, resolved.serviceName)
	if err != nil {
		return nil, err
	}
	if err := validateCompactPlaceholders(role, components); err != nil {
		return nil, fmt.Errorf("role %s: %w", role.Name, err)
	}

	return &CompactRole{
		Name:             role.Name,
		Members:          resolved.members,
		ExcludedOrdinals: resolved.excluded,
		Ports:            discoveryPorts(role.ServicePorts),
		Components:       components,
	}, nil
}

func compactComponents(
	workloadName string,
	role *workloadsv1alpha2.RoleSpec,
	serviceName string,
) ([]CompactComponent, error) {
	ccp := role.GetCustomComponentsPattern()
	lwp := role.GetLeaderWorkerPattern()

	switch {
	case ccp != nil:
		components := make([]CompactComponent, 0, len(ccp.Components))
		for _, comp := range ccp.Components {
			// The legacy address loop emits no address for a non-positive
			// size; normalize the compact field to the same zero-size meaning.
			size := ptr.Deref(comp.Size, 1)
			if size < 0 {
				size = 0
			}
			// An explicit component ServiceName overrides the shared headless
			// service as the pod subdomain.
			svcName := comp.ServiceName
			if svcName == "" {
				svcName = serviceName
			}
			components = append(components, CompactComponent{
				Name:   comp.Name,
				Size:   int(size),
				Offset: 0,
				Base: fmt.Sprintf(
					"%s-{roleIndex}-%s-{componentIndex}.%s",
					workloadName, comp.Name, svcName,
				),
			})
		}
		return components, nil
	case lwp != nil:
		size := int(ptr.Deref(lwp.Size, 1))
		base := fmt.Sprintf("%s-{roleIndex}-{componentIndex}.%s", workloadName, serviceName)
		components := []CompactComponent{{
			Name:   "leader",
			Size:   1,
			Offset: 0,
			Base:   base,
		}}
		if size > 1 {
			components = append(components, CompactComponent{
				Name:   "worker",
				Size:   size - 1,
				Offset: 1,
				Base:   base,
			})
		}
		return components, nil
	default:
		return []CompactComponent{{
			Name:   role.Name,
			Size:   1,
			Offset: 0,
			Base:   fmt.Sprintf("%s-{roleIndex}.%s", workloadName, serviceName),
		}}, nil
	}
}

var compactPlaceholderPattern = regexp.MustCompile(`\{[^{}]+\}`)

// validateCompactPlaceholders rejects templates that could not decode to the
// addresses produced by the v1alpha1 builder. Unknown placeholders and a
// pattern's missing placeholder are controller bugs.
func validateCompactPlaceholders(role *workloadsv1alpha2.RoleSpec, components []CompactComponent) error {
	required := map[string]bool{"{roleIndex}": true}
	if role.GetCustomComponentsPattern() != nil || role.GetLeaderWorkerPattern() != nil {
		required["{componentIndex}"] = true
	}
	for _, component := range components {
		found := make(map[string]bool)
		for _, placeholder := range compactPlaceholderPattern.FindAllString(component.Base, -1) {
			found[placeholder] = true
		}
		for placeholder, needed := range required {
			if needed && !found[placeholder] {
				return fmt.Errorf("component %s base %q is missing placeholder %s", component.Name, component.Base, placeholder)
			}
		}
		for placeholder := range found {
			if !required[placeholder] {
				return fmt.Errorf("component %s base %q contains unknown placeholder %s", component.Name, component.Base, placeholder)
			}
		}
	}
	return nil
}

func (b *ConfigBuilder) getRoleNames() []string {
	names := make([]string, 0, len(b.rbg.Spec.Roles))
	for _, r := range b.rbg.Spec.Roles {
		names = append(names, r.Name)
	}
	return names
}

func (p *LegacyPlan) buildRolesInfo() (RolesInfo, error) {
	roles := make(RolesInfo, len(p.roles))
	for _, resolved := range p.roles {
		instances, err := resolved.buildInstances()
		if err != nil {
			return nil, err
		}
		roles[resolved.role.Name] = RoleInstances{Size: len(instances), Instances: instances}
	}
	return roles, nil
}

func (r roleDiscovery) buildInstances() ([]Instance, error) {
	// Skip ordinal expansion for zero-address roles, even at huge replica counts.
	if count, _ := legacyAddressMetrics(r.workloadName, r.role, r.serviceName, 0); count == 0 {
		return nil, nil
	}
	excluded, err := ordinals.Parse(r.excluded)
	if err != nil {
		return nil, err
	}
	members, err := excluded.Members(r.members)
	if err != nil {
		return nil, err
	}
	ports := discoveryPorts(r.role.ServicePorts)
	var instances []Instance
	for _, i := range members {
		for _, addr := range memberAddresses(r.workloadName, r.role, r.serviceName, i) {
			instances = append(instances, Instance{Address: addr, Ports: maps.Clone(ports)})
		}
	}
	return instances, nil
}

func discoveryPorts(ports []corev1.ServicePort) map[string]int32 {
	if len(ports) == 0 {
		return nil
	}
	result := make(map[string]int32, len(ports))
	for _, port := range ports {
		result[generatePortKey(port)] = port.Port
	}
	return result
}

func generatePortKey(port corev1.ServicePort) string {
	if port.Name != "" {
		return strings.ToLower(strings.ReplaceAll(port.Name, "-", "_"))
	}
	return fmt.Sprintf("port%d", port.Port)
}

// memberAddresses returns the v1alpha1 addresses for one selected member.
func memberAddresses(
	workloadName string,
	role *workloadsv1alpha2.RoleSpec,
	serviceName string,
	ordinal int,
) []string {
	ccp := role.GetCustomComponentsPattern()
	lwp := role.GetLeaderWorkerPattern()
	i := int32(ordinal)
	var addresses []string

	switch {
	case ccp != nil:
		for _, comp := range ccp.Components {
			// an explicit component ServiceName overrides the shared headless service as the pod subdomain.
			svcName := comp.ServiceName
			if svcName == "" {
				svcName = serviceName
			}
			for j := int32(0); j < ptr.Deref(comp.Size, 1); j++ {
				addresses = append(addresses, fmt.Sprintf(
					"%s-%d-%s-%d.%s",
					workloadName, i, comp.Name, j, svcName,
				))
			}
		}
	case lwp != nil:
		size := int64(1)
		if lwp.Size != nil {
			size = int64(*lwp.Size)
		}
		addresses = append(addresses, fmt.Sprintf("%s-%d-0.%s", workloadName, i, serviceName))
		for j := int64(0); j < size-1; j++ {
			addresses = append(addresses, fmt.Sprintf("%s-%d-%d.%s", workloadName, i, j+1, serviceName))
		}
	default:
		addresses = append(addresses, fmt.Sprintf("%s-%d.%s", workloadName, i, serviceName))
	}

	return addresses
}

// legacyAddressMetrics returns the number of v1alpha1 instance entries per
// member and a conservative serialized byte length that accounts for the
// decimal widths of the largest ordinal and component index. It never
// materializes addresses, so it is safe for huge component sizes.
func legacyAddressMetrics(
	workloadName string,
	role *workloadsv1alpha2.RoleSpec,
	serviceName string,
	maxOrdinal int64,
) (int64, int64) {
	ccp := role.GetCustomComponentsPattern()
	lwp := role.GetLeaderWorkerPattern()
	portBytes := legacyPortBytes(role.ServicePorts)
	ordinalDigits := int64(decimalWidth(maxOrdinal))
	componentDigits := int64(decimalWidth(maxLegacyComponentIndex(role)))

	switch {
	case ccp != nil:
		var count, entryBytes int64
		for _, comp := range ccp.Components {
			svcName := comp.ServiceName
			if svcName == "" {
				svcName = serviceName
			}
			size := int64(ptr.Deref(comp.Size, 1))
			if size < 0 {
				size = 0
			}
			count = saturatingAdd(count, size)
			entryBytes = saturatingAdd(entryBytes, saturatingMul(size, saturatingAdd(
				int64(len(workloadName)+len(comp.Name)+len(svcName))+
					ordinalDigits+componentDigits+4+int64(legacyInstanceLineOverhead),
				portBytes,
			)))
		}
		return count, entryBytes
	case lwp != nil:
		size := int64(ptr.Deref(lwp.Size, 1))
		if size < 1 {
			size = 1
		}
		return size, saturatingMul(size, saturatingAdd(
			int64(len(workloadName)+len(serviceName))+ordinalDigits+componentDigits+3+int64(legacyInstanceLineOverhead),
			portBytes,
		))
	default:
		return 1, saturatingAdd(
			int64(len(workloadName)+len(serviceName))+ordinalDigits+2+int64(legacyInstanceLineOverhead),
			portBytes,
		)
	}
}

func decimalWidth(value int64) int {
	if value < 0 {
		return 1
	}
	return len(strconv.FormatInt(value, 10))
}

func maxLegacyComponentIndex(role *workloadsv1alpha2.RoleSpec) int64 {
	if ccp := role.GetCustomComponentsPattern(); ccp != nil {
		var max int64
		for _, comp := range ccp.Components {
			size := int64(ptr.Deref(comp.Size, 1))
			if size < 1 {
				continue
			}
			if index := size - 1; index > max {
				max = index
			}
		}
		return max
	}
	if lwp := role.GetLeaderWorkerPattern(); lwp != nil {
		size := int64(ptr.Deref(lwp.Size, 1))
		if size < 1 {
			return 0
		}
		return size - 1
	}
	return 0
}

// legacyInstanceLineOverhead is the YAML cost of one list entry beyond the
// address itself: the newline plus "    - address: ".
const legacyInstanceLineOverhead = 1 + len("    - address: ")

// legacyPortsHeaderOverhead is the YAML cost of the per-instance ports mapping:
// a newline, the sibling indentation, and "ports:".
const legacyPortsHeaderOverhead = 1 + len("      ports:")

// legacyPortLineOverhead is the YAML cost of one port entry beyond its key and
// value: a newline, child indentation, and ": ".
const legacyPortLineOverhead = 1 + len("        ") + len(": ")

// legacyPortBytes estimates the serialized cost of the port map copied onto
// every legacy instance entry.
func legacyPortBytes(ports []corev1.ServicePort) int64 {
	if len(ports) == 0 {
		return 0
	}
	total := int64(legacyPortsHeaderOverhead)
	for _, port := range ports {
		total = saturatingAdd(total, int64(
			len(generatePortKey(port))+
				len(strconv.Itoa(int(port.Port)))+
				legacyPortLineOverhead,
		))
	}
	return total
}

func saturatingAdd(left, right int64) int64 {
	if right > 0 && left > math.MaxInt64-right {
		return math.MaxInt64
	}
	if right < 0 && left < math.MinInt64-right {
		return math.MinInt64
	}
	return left + right
}

func saturatingMul(left, right int64) int64 {
	if left == 0 || right == 0 {
		return 0
	}
	if left > 0 && right > 0 && left > math.MaxInt64/right {
		return math.MaxInt64
	}
	if left > 0 && right < 0 && right < math.MinInt64/left {
		return math.MinInt64
	}
	if left < 0 && right > 0 && left < math.MinInt64/right {
		return math.MinInt64
	}
	if left < 0 && right < 0 && left < math.MaxInt64/right {
		return math.MaxInt64
	}
	return left * right
}

// legacyDocumentOverheadBytes is a conservative fixed allowance for the YAML
// document, group, and role scaffolding outside instance entries.
const legacyDocumentOverheadBytes = 1 << 10

// legacyRoleOverheadBytes is a conservative per-role allowance for the role
// header, size, instances header, and indentation outside instance entries.
const legacyRoleOverheadBytes = 1 << 8

// LegacySizeUpperBound estimates a conservative upper bound for the serialized
// v1alpha1 content without enumerating instances or materializing addresses.
// It lets the controller reject an oversized rollback before allocating the
// full instance list.
func (b *ConfigBuilder) LegacySizeUpperBound(ctx context.Context) (int64, error) {
	plan, err := b.PrepareLegacy(ctx)
	if err != nil {
		return 0, err
	}
	return plan.SizeUpperBound()
}

// SizeUpperBound estimates the v1alpha1 content without enumerating members.
func (p *LegacyPlan) SizeUpperBound() (int64, error) {
	total := int64(legacyDocumentOverheadBytes) + int64(len(p.roles))*int64(legacyRoleOverheadBytes)
	for _, r := range p.roles {
		if r.members == 0 {
			continue
		}
		excluded, err := ordinals.Parse(r.excluded)
		if err != nil {
			return 0, fmt.Errorf("role %s: parse excluded ordinals: %w", r.role.Name, err)
		}
		maxOrdinal := int64(r.members) + int64(excluded.Count()) - 1
		_, entryBytes := legacyAddressMetrics(r.workloadName, r.role, r.serviceName, maxOrdinal)
		total = saturatingAdd(total, saturatingMul(int64(r.members), entryBytes))
	}
	return total, nil
}

func semanticallyEqualConfigmap(old, new *corev1.ConfigMap) (bool, string) {
	if old == nil && new == nil {
		return true, ""
	}
	if old == nil || new == nil {
		return false, fmt.Sprintf("nil mismatch: old=%v, new=%v", old, new)
	}
	// Defensive copy to prevent side effects
	oldCopy := old.DeepCopy()
	newCopy := new.DeepCopy()

	oldCopy.Annotations = utils.FilterSystemAnnotations(oldCopy.Annotations)
	newCopy.Annotations = utils.FilterSystemAnnotations(newCopy.Annotations)

	objectMetaIgnoreOpts := cmpopts.IgnoreFields(
		metav1.ObjectMeta{},
		"ResourceVersion",
		"UID",
		"CreationTimestamp",
		"Generation",
		"ManagedFields",
		"SelfLink",
	)

	opts := cmp.Options{
		objectMetaIgnoreOpts,
		cmpopts.SortSlices(
			func(a, b metav1.OwnerReference) bool {
				return a.UID < b.UID // Make OwnerReferences comparison order-insensitive
			},
		),
		cmpopts.EquateEmpty(),
	}

	diff := cmp.Diff(oldCopy, newCopy, opts)
	return diff == "", diff
}

// Both formats use committed membership when the role has selective scaling.
// A new set has no committed target, so only valid input can seed its members.
func (b *ConfigBuilder) memberSummary(role *workloadsv1alpha2.RoleSpec, set *workloadsv1alpha2.RoleInstanceSet) (int, string, error) {
	replicas := int(*role.Replicas)
	if !workloadsv1alpha2.IsStatefulRole(role) {
		return replicas, "", nil
	}
	invalid := workloadsv1alpha2.ValidateRoleExcludedOrdinals(b.rbg, role) != nil
	record, present := role.Annotations[constants.ExcludedOrdinalsAnnotationKey]
	key := constants.ExcludedOrdinalsAnnotationKey
	if set == nil {
		if invalid {
			return 0, "", nil
		}
	} else {
		key = constants.CommittedSkipOrdinalsAnnotationKey
		record = set.Annotations[key]
		if !invalid && !present && record == "" {
			return replicas, "", nil
		}
		owner := metav1.GetControllerOfNoCopy(set)
		// The selective writer can reclaim a dense orphan, never a sparse one.
		denseOrphan := owner == nil && record == "" && set.Labels[constants.GroupNameLabelKey] == b.rbg.Name
		if !denseOrphan && (owner == nil || owner.UID != b.rbg.UID) {
			return 0, "", fmt.Errorf("discovery RIS %s has a different controller owner", set.Name)
		}
		replicas = int(ptr.Deref(set.Spec.Replicas, 0))
	}
	excluded, err := ordinals.Parse(record)
	if err != nil {
		return 0, "", fmt.Errorf("role %s: invalid %s: %w", role.Name, key, err)
	}
	summary, err := ordinals.Summarize(replicas, excluded)
	if err != nil {
		return 0, "", fmt.Errorf("role %s: summarize membership: %w", role.Name, err)
	}
	return replicas, summary, nil
}
