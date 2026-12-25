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
	"fmt"
	"sync"
	"time"

	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// Kind names of the group's kinds, shared by the profile-reference listing,
// the owner checks and the invalid-error constructors.
const (
	roleBasedGroupKind    = "RoleBasedGroup"
	roleBasedGroupSetKind = "RoleBasedGroupSet"
)

// engineRuntimeLabelConvergence tracks whether the has-engine-runtimes
// label scan has completed at least once with no mismatch since this
// process started. Until then the admission webhook keeps using the
// unscoped reference lookup, so the upgrade window before the backfill
// converges cannot admit a write that pre-label referencing objects should
// have blocked.
var engineRuntimeLabelConvergence struct {
	mu sync.RWMutex

	converged      bool
	driftEpoch     uint64
	completedEpoch uint64
}

// engineRuntimeLabelStartupScanner converges the process-local gate on every
// webhook replica, including replicas that never become leader and therefore
// never run the profile controller. It reads through the manager's shared
// cache and never writes.
type engineRuntimeLabelStartupScanner struct {
	reader     client.Reader
	cache      cache.Cache
	retryAfter time.Duration
	drift      chan struct{}

	nextMismatchLog time.Time // only accessed by the scan loop
}

// SetEngineRuntimeLabelConverged records whether the has-engine-runtimes
// label backfill has converged. It is exported for tests; production code
// drives the scanner through CompleteEngineRuntimeLabelScan, and the state
// resets on process restart.
func SetEngineRuntimeLabelConverged(converged bool) {
	engineRuntimeLabelConvergence.mu.Lock()
	defer engineRuntimeLabelConvergence.mu.Unlock()
	engineRuntimeLabelConvergence.converged = converged
	if !converged {
		engineRuntimeLabelConvergence.driftEpoch++
	}
}

// EngineRuntimeLabelConverged reports whether the has-engine-runtimes label
// backfill has converged in this process. Admission falls back to the
// unscoped reference lookup while it has not.
func EngineRuntimeLabelConverged() bool {
	engineRuntimeLabelConvergence.mu.RLock()
	defer engineRuntimeLabelConvergence.mu.RUnlock()
	return engineRuntimeLabelConvergence.converged
}

// BeginEngineRuntimeLabelScan returns the current drift epoch for a label
// backfill scan. The scan must complete only if that epoch is unchanged.
func BeginEngineRuntimeLabelScan() uint64 {
	engineRuntimeLabelConvergence.mu.RLock()
	defer engineRuntimeLabelConvergence.mu.RUnlock()
	return engineRuntimeLabelConvergence.driftEpoch
}

// EngineRuntimeLabelDriftedSince reports whether label drift was recorded after
// the scan that began at epoch. A scan that cannot complete, because an object
// is skipped or waits for its retry, uses it to learn that it needs a rescan.
func EngineRuntimeLabelDriftedSince(epoch uint64) bool {
	engineRuntimeLabelConvergence.mu.RLock()
	defer engineRuntimeLabelConvergence.mu.RUnlock()
	return engineRuntimeLabelConvergence.driftEpoch != epoch
}

// CompleteEngineRuntimeLabelScan marks the label scan converged only when
// no drift event arrived while it was running, and reports whether the gate
// is converged afterwards. A false result means the scan read state that a
// drift event has since invalidated, so the caller must scan again to
// repair it.
func CompleteEngineRuntimeLabelScan(epoch uint64) bool {
	engineRuntimeLabelConvergence.mu.Lock()
	defer engineRuntimeLabelConvergence.mu.Unlock()
	if epoch < engineRuntimeLabelConvergence.completedEpoch {
		// A newer scan has already completed; a stale overlapping scan must
		// not demote its result.
		return engineRuntimeLabelConvergence.converged
	}
	engineRuntimeLabelConvergence.completedEpoch = epoch
	if engineRuntimeLabelConvergence.driftEpoch != epoch {
		engineRuntimeLabelConvergence.converged = false
		return false
	}
	engineRuntimeLabelConvergence.converged = true
	return true
}

// MarkEngineRuntimeLabelDrift records detected engine-runtime label drift and
// invalidates any in-flight scan. Callers decide what constitutes drift; the
// scanner uses the full label/spec predicate, so this includes a referencing
// object missing the label, a wrong label value, or a stale label on an
// object with no references.
func MarkEngineRuntimeLabelDrift() {
	engineRuntimeLabelConvergence.mu.Lock()
	defer engineRuntimeLabelConvergence.mu.Unlock()
	engineRuntimeLabelConvergence.driftEpoch++
	engineRuntimeLabelConvergence.converged = false
}

// Start scans this replica's cache and then waits for RBG/RBGSet events.
// A scan error retries after a delay; a mismatch does not poll. The leader's
// backfill (or any later write) emits a label event that wakes this scanner.
func (s *engineRuntimeLabelStartupScanner) Start(ctx context.Context) error {
	if s.drift == nil {
		s.drift = make(chan struct{}, 1)
	}
	if s.cache != nil {
		if err := s.watch(ctx); err != nil {
			return err
		}
	}
	for {
		if s.cache != nil && !s.cache.WaitForCacheSync(ctx) {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(s.retryAfter):
			}
			continue
		}
		epoch := BeginEngineRuntimeLabelScan()
		converged, err := s.scan(ctx)
		if err == nil {
			if converged {
				CompleteEngineRuntimeLabelScan(epoch)
			}
			select {
			case <-ctx.Done():
				return nil
			case <-s.drift:
				continue
			}
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(s.retryAfter):
		}
	}
}

func (s *engineRuntimeLabelStartupScanner) watch(ctx context.Context) error {
	rbgInformer, err := s.cache.GetInformer(ctx, &RoleBasedGroup{})
	if err != nil {
		return fmt.Errorf("get rolebasedgroup informer for engine runtime label convergence: %w", err)
	}
	if _, err := rbgInformer.AddEventHandler(s.eventHandler()); err != nil {
		return fmt.Errorf("watch rolebasedgroups for engine runtime label convergence: %w", err)
	}

	rbgsInformer, err := s.cache.GetInformer(ctx, &RoleBasedGroupSet{})
	if err != nil {
		return fmt.Errorf("get rolebasedgroupset informer for engine runtime label convergence: %w", err)
	}
	if _, err := rbgsInformer.AddEventHandler(s.eventHandler()); err != nil {
		return fmt.Errorf("watch rolebasedgroupsets for engine runtime label convergence: %w", err)
	}
	return nil
}

func (s *engineRuntimeLabelStartupScanner) eventHandler() toolscache.ResourceEventHandler {
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if !s.objectMatches(obj) {
				s.markDrift(obj)
				s.wake()
			}
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			oldMatch, oldValid := s.objectMatchState(oldObj)
			newMatch, newValid := s.objectMatchState(newObj)
			if !oldValid || !newValid || oldMatch == newMatch {
				return
			}
			if newMatch {
				s.wake()
				return
			}
			s.markDrift(newObj)
			s.wake()
		},
		DeleteFunc: func(obj interface{}) {
			if !s.objectMatches(obj) {
				s.wake()
			}
		},
	}
}

func (s *engineRuntimeLabelStartupScanner) markDrift(obj interface{}) {
	switch typed := obj.(type) {
	case *RoleBasedGroup:
		if !EngineRuntimeLabelMatchesSpec(typed.Labels, &typed.Spec) {
			MarkEngineRuntimeLabelDrift()
		}
	case *RoleBasedGroupSet:
		if !EngineRuntimeLabelMatchesSpec(typed.Labels, &typed.Spec.GroupTemplate.Spec) {
			MarkEngineRuntimeLabelDrift()
		}
	}
}

func (s *engineRuntimeLabelStartupScanner) objectMatches(obj interface{}) bool {
	matches, valid := s.objectMatchState(obj)
	return valid && matches
}

func (s *engineRuntimeLabelStartupScanner) objectMatchState(obj interface{}) (bool, bool) {
	switch typed := obj.(type) {
	case *RoleBasedGroup:
		return EngineRuntimeLabelMatchesSpec(typed.Labels, &typed.Spec), true
	case *RoleBasedGroupSet:
		return EngineRuntimeLabelMatchesSpec(typed.Labels, &typed.Spec.GroupTemplate.Spec), true
	default:
		return false, false
	}
}

func (s *engineRuntimeLabelStartupScanner) wake() {
	select {
	case s.drift <- struct{}{}:
	default:
	}
}

// NeedLeaderElection reports that the scanner must run on every webhook
// replica, not only on the leader.
func (s *engineRuntimeLabelStartupScanner) NeedLeaderElection() bool {
	return false
}

// scan reports whether every live RoleBasedGroup and
// RoleBasedGroupSet carries the label state implied by its spec.
func (s *engineRuntimeLabelStartupScanner) scan(ctx context.Context) (bool, error) {
	rbgList := &RoleBasedGroupList{}
	if err := s.reader.List(ctx, rbgList); err != nil {
		return false, fmt.Errorf("list rolebasedgroups for engine runtime label convergence: %w", err)
	}
	for i := range rbgList.Items {
		if !EngineRuntimeLabelMatchesSpec(rbgList.Items[i].Labels, &rbgList.Items[i].Spec) {
			s.logMismatch(ctx, roleBasedGroupKind, &rbgList.Items[i])
			return false, nil
		}
	}

	rbgsList := &RoleBasedGroupSetList{}
	if err := s.reader.List(ctx, rbgsList); err != nil {
		return false, fmt.Errorf("list rolebasedgroupsets for engine runtime label convergence: %w", err)
	}
	for i := range rbgsList.Items {
		if !EngineRuntimeLabelMatchesSpec(rbgsList.Items[i].Labels, &rbgsList.Items[i].Spec.GroupTemplate.Spec) {
			s.logMismatch(ctx, roleBasedGroupSetKind, &rbgsList.Items[i])
			return false, nil
		}
	}
	return true, nil
}

func (s *engineRuntimeLabelStartupScanner) logMismatch(ctx context.Context, kind string, obj client.Object) {
	now := time.Now()
	if now.Before(s.nextMismatchLog) {
		return
	}
	s.nextMismatchLog = now.Add(s.retryAfter)
	klog.FromContext(ctx).Info("Engine runtime label mismatch keeps profile lookups unscoped",
		"kind", kind, "object", client.ObjectKeyFromObject(obj).String())
}

// EngineRuntimeLabelMatchesSpec reports whether an object's top-level label
// state agrees with whether its roles reference any engine runtime profile.
func EngineRuntimeLabelMatchesSpec(labels map[string]string, spec *RoleBasedGroupSpec) bool {
	if roleSpecReferencesEngineRuntime(spec) {
		return labels[constants.HasEngineRuntimesLabelKey] == constants.HasEngineRuntimesLabelValue
	}
	_, present := labels[constants.HasEngineRuntimesLabelKey]
	return !present
}

// EngineRuntimeProfileReference names one live referencing object of a
// ClusterEngineRuntimeProfile.
//
// +kubebuilder:object:generate=false
type EngineRuntimeProfileReference struct {
	// Kind is the referencing object's kind: RoleBasedGroup or
	// RoleBasedGroupSet.
	Kind string
	// Namespace is the referencing object's namespace (empty for
	// cluster-scoped referencing kinds; both kinds are namespaced today,
	// so it is always set).
	Namespace string
	// Name is the referencing object's name.
	Name string
}

// String renders the reference as <kind> <namespace>/<name>.
func (r EngineRuntimeProfileReference) String() string {
	return fmt.Sprintf("%s %s/%s", r.Kind, r.Namespace, r.Name)
}

// ListEngineRuntimeProfileReferences returns every live object carrying an
// engineRuntimes entry naming the profile: RoleBasedGroups across all
// namespaces plus the group templates of RoleBasedGroupSets — a set's
// group template counts as a reference even at zero replicas, no child
// RoleBasedGroup required. reader must be uncached (mgr.GetAPIReader()):
// the admission webhook cannot trust informer cache freshness when
// deciding whether a profile is frozen (KEP-531 Profile Mutability).
//
// The Lists are scoped to objects carrying the has-engine-runtimes label.
// The label bounds the response to objects labeled as using any engine
// runtime profile, not the work kube-apiserver does to find them: it still
// matches the selector against every RoleBasedGroup and RoleBasedGroupSet,
// in memory from its watch cache or by reading every object from etcd,
// depending on the Kubernetes and etcd versions (KEP-531 Profile
// Mutability). The entries naming profileName are picked out locally. The
// admission caller confirms a zero result with the unscoped variant, which
// goes through every object again and returns them all, so a write to an
// unreferenced profile costs more than the unscoped lookup alone. The label
// is maintained on every RoleBasedGroup and RoleBasedGroupSet write by the
// admission defaulters and backfilled by the profile controller for objects
// that predate it; see ListAllEngineRuntimeProfileReferences for the
// unscoped variant.
func ListEngineRuntimeProfileReferences(
	ctx context.Context,
	reader client.Reader,
	profileName string,
) ([]EngineRuntimeProfileReference, error) {
	return listEngineRuntimeProfileReferences(ctx, reader, profileName,
		client.HasLabels{constants.HasEngineRuntimesLabelKey})
}

// ListAllEngineRuntimeProfileReferences is the label-independent variant of
// ListEngineRuntimeProfileReferences. It is the migration and authority
// path: the profile controller uses it (through the manager's informer
// cache) to count references and to backfill the has-engine-runtimes label
// onto referencing objects written before the label existed.
func ListAllEngineRuntimeProfileReferences(
	ctx context.Context,
	reader client.Reader,
	profileName string,
) ([]EngineRuntimeProfileReference, error) {
	return listEngineRuntimeProfileReferences(ctx, reader, profileName)
}

func listEngineRuntimeProfileReferences(
	ctx context.Context,
	reader client.Reader,
	profileName string,
	listOpts ...client.ListOption,
) ([]EngineRuntimeProfileReference, error) {
	var refs []EngineRuntimeProfileReference

	rbgList := &RoleBasedGroupList{}
	if err := reader.List(ctx, rbgList, listOpts...); err != nil {
		return nil, fmt.Errorf("list rolebasedgroups: %w", err)
	}
	for i := range rbgList.Items {
		rbg := &rbgList.Items[i]
		if roleSpecReferencesProfile(&rbg.Spec, profileName) {
			refs = append(refs, EngineRuntimeProfileReference{
				Kind:      roleBasedGroupKind,
				Namespace: rbg.Namespace,
				Name:      rbg.Name,
			})
		}
	}

	rbgsList := &RoleBasedGroupSetList{}
	if err := reader.List(ctx, rbgsList, listOpts...); err != nil {
		return nil, fmt.Errorf("list rolebasedgroupsets: %w", err)
	}
	for i := range rbgsList.Items {
		rbgs := &rbgsList.Items[i]
		if roleSpecReferencesProfile(&rbgs.Spec.GroupTemplate.Spec, profileName) {
			refs = append(refs, EngineRuntimeProfileReference{
				Kind:      roleBasedGroupSetKind,
				Namespace: rbgs.Namespace,
				Name:      rbgs.Name,
			})
		}
	}
	return refs, nil
}

// roleSpecReferencesProfile reports whether any role of the spec carries
// an engineRuntimes entry with the given profileName.
func roleSpecReferencesProfile(spec *RoleBasedGroupSpec, profileName string) bool {
	for i := range spec.Roles {
		for _, er := range spec.Roles[i].EngineRuntimes {
			if er.ProfileName == profileName {
				return true
			}
		}
	}
	return false
}

// SetHasEngineRuntimesLabel keeps the has-engine-runtimes label on a
// RoleBasedGroup in sync with whether any of its roles references an
// engine runtime profile. The admission defaulters call it on every write
// so the webhook's label-scoped reference lookup cannot miss a reference
// created after the lookup's label maintenance shipped.
func SetHasEngineRuntimesLabel(rbg *RoleBasedGroup) {
	if rbg.Labels == nil && roleSpecReferencesEngineRuntime(&rbg.Spec) {
		rbg.Labels = make(map[string]string, 1)
	}
	setHasEngineRuntimesLabel(rbg.Labels, roleSpecReferencesEngineRuntime(&rbg.Spec))
}

// SetRoleBasedGroupSetHasEngineRuntimesLabel is the RoleBasedGroupSet
// counterpart of SetHasEngineRuntimesLabel, keyed on the set's group
// template: a set whose template references a profile counts as a live
// reference even at zero replicas.
func SetRoleBasedGroupSetHasEngineRuntimesLabel(rbgs *RoleBasedGroupSet) {
	if rbgs.Labels == nil && roleSpecReferencesEngineRuntime(&rbgs.Spec.GroupTemplate.Spec) {
		rbgs.Labels = make(map[string]string, 1)
	}
	setHasEngineRuntimesLabel(rbgs.Labels, roleSpecReferencesEngineRuntime(&rbgs.Spec.GroupTemplate.Spec))
}

// setHasEngineRuntimesLabel upserts or removes the label value in place.
// A nil map means the object carries no labels: if the label must be
// removed the map can stay nil, so callers only allocate when setting it.
func setHasEngineRuntimesLabel(labels map[string]string, references bool) {
	if references {
		labels[constants.HasEngineRuntimesLabelKey] = constants.HasEngineRuntimesLabelValue
		return
	}
	delete(labels, constants.HasEngineRuntimesLabelKey)
}

// roleSpecReferencesEngineRuntime reports whether any role of the spec
// carries an engineRuntimes entry with any profile name.
func roleSpecReferencesEngineRuntime(spec *RoleBasedGroupSpec) bool {
	for i := range spec.Roles {
		if len(spec.Roles[i].EngineRuntimes) > 0 {
			return true
		}
	}
	return false
}
