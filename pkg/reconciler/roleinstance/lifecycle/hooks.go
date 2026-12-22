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

package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/lru"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// WarningTracker suppresses repeated warnings on retries of the same object.
// Eviction or restart can repeat an event but never affects authorization.
type WarningTracker struct {
	once   sync.Once
	recent *lru.Cache
}

// Observe reports a changed warning. An empty message clears the prior warning.
func (w *WarningTracker) Observe(recorder record.EventRecorder, obj client.Object, reason, message string) {
	w.once.Do(func() { w.recent = lru.New(4096) })
	key := struct {
		uid    types.UID
		reason string
	}{obj.GetUID(), reason}
	if message == "" {
		w.recent.Remove(key)
		return
	}
	if key.uid != "" {
		if prev, ok := w.recent.Get(key); ok && prev == message {
			return
		}
		w.recent.Add(key, message)
	}
	recorder.Event(obj, v1.EventTypeWarning, reason, message)
}

// HookControl implements the KEP-527 runtime metadata protocol.
type HookControl struct {
	client.Client
}

// NewHookControl creates a KEP-527 lifecycle-hook controller.
func NewHookControl(c client.Client) *HookControl {
	return &HookControl{Client: c}
}

// HookState returns the current runtime hook state.
func HookState(instance *workloadsv1alpha2.RoleInstance) constants.RoleInstanceLifecycleHookStateType {
	if instance == nil {
		return ""
	}
	return constants.RoleInstanceLifecycleHookStateType(instance.Labels[constants.RoleInstanceLifecycleHookStateKey])
}

// PendingSignals returns the configured signal labels that still match.
func PendingSignals(instance *workloadsv1alpha2.RoleInstance, hook *workloadsv1alpha2.RoleInstanceLifecycleHook) []string {
	if instance == nil || hook == nil {
		return nil
	}
	var pending []string
	for key, value := range hook.SignalLabels {
		// A missing label and a label set to "" both read as "". Require the
		// key to exist so an empty-valued signal is released by label removal
		// instead of blocking the operation forever.
		if got, exists := instance.Labels[key]; exists && got == value {
			pending = append(pending, key)
		}
	}
	slices.Sort(pending)
	return pending
}

// HookReleased reports whether every configured signal label no longer matches.
func HookReleased(instance *workloadsv1alpha2.RoleInstance, hook *workloadsv1alpha2.RoleInstanceLifecycleHook) bool {
	return len(PendingSignals(instance, hook)) == 0
}

// EnterHook writes the hook state, signal labels, and the durable key record
// in one RoleInstance metadata write, then propagates the labels to Pods.
func (c *HookControl) EnterHook(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	state constants.RoleInstanceLifecycleHookStateType,
	hook *workloadsv1alpha2.RoleInstanceLifecycleHook,
	pods []*v1.Pod,
) error {
	if instance == nil {
		return nil
	}
	if hook == nil {
		return c.SetHookState(ctx, instance, state, pods)
	}

	if err := c.PublishHook(ctx, instance, state, hook); err != nil {
		return err
	}
	return c.mirrorSignalLabels(ctx, instance, pods)
}

// PublishHook persists a hook on its authoritative RI. The caller must sync
// the Pod mirrors, which can be delayed until after status for postReady.
func (c *HookControl) PublishHook(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	state constants.RoleInstanceLifecycleHookStateType,
	hook *workloadsv1alpha2.RoleInstanceLifecycleHook,
) error {
	base := instance.DeepCopy()
	if instance.Labels == nil {
		instance.Labels = make(map[string]string)
	}
	if instance.Annotations == nil {
		instance.Annotations = make(map[string]string)
	}
	instance.Labels[constants.RoleInstanceLifecycleHookStateKey] = string(state)
	// A new operation supersedes any outstanding signals. Keep their keys
	// recorded until the same transition has reached every Pod mirror.
	recorded := transitionKeys(base)
	for key := range recorded {
		delete(instance.Labels, key)
	}
	for key, value := range hook.SignalLabels {
		instance.Labels[key] = value
	}
	instance.Annotations[constants.RoleInstanceLifecycleHookSignalLabelKeys] =
		formatSignalKeys(unionSignalKeys(recorded, hook.SignalLabels))

	// Retry if the executor acknowledged a signal or the target changed.
	return c.Patch(ctx, instance, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// SetHookState leaves a hook without arming another one. Clear any
// outstanding signals in the same write, including on cancellation.
func (c *HookControl) SetHookState(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	state constants.RoleInstanceLifecycleHookStateType,
	pods []*v1.Pod,
) error {
	if instance == nil {
		return nil
	}
	base := instance.DeepCopy()
	if state == "" {
		if instance.Labels == nil || instance.Labels[constants.RoleInstanceLifecycleHookStateKey] == "" {
			return nil
		}
		delete(instance.Labels, constants.RoleInstanceLifecycleHookStateKey)
	} else {
		if instance.Labels == nil {
			instance.Labels = make(map[string]string)
		}
		instance.Labels[constants.RoleInstanceLifecycleHookStateKey] = string(state)
	}
	recorded := transitionKeys(base)
	if len(recorded) > 0 {
		instance.Annotations[constants.RoleInstanceLifecycleHookSignalLabelKeys] = formatSignalKeys(recorded)
	}
	for key := range recorded {
		delete(instance.Labels, key)
	}
	if err := c.Patch(ctx, instance,
		client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	// Once granted, retry any superseded signals after the workload and
	// status have progressed, just like the original asynchronous postReady.
	retiredPostReady := state == "" && HookState(base) == constants.RoleInstanceHookStatePostReady && instance.DeletionTimestamp == nil
	if retiredPostReady || state == constants.RoleInstanceHookStateUpdating || state == constants.RoleInstanceHookStateRecovering {
		return nil
	}
	return c.mirrorSignalLabels(ctx, instance, pods)
}

// EnsurePreDeleteFinalizer adds the reserved finalizer before deletion can begin.
func (c *HookControl) EnsurePreDeleteFinalizer(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
) (bool, error) {
	if instance == nil || (controllerutil.ContainsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer) &&
		instance.Labels[constants.RoleInstancePreDeleteGuardLabelKey] == "true") {
		return false, nil
	}
	base := instance.DeepCopy()
	controllerutil.AddFinalizer(instance, constants.RoleInstancePreDeleteFinalizer)
	if instance.Labels == nil {
		instance.Labels = make(map[string]string)
	}
	// The guard label routes the RI DELETE webhook to exactly the instances
	// the finalizer protects. It must land in the same write as the finalizer
	// so webhook routing never lags the protection.
	instance.Labels[constants.RoleInstancePreDeleteGuardLabelKey] = "true"
	// The optimistic lock keeps a plain merge patch from replacing the whole
	// finalizer array when another writer adds a finalizer concurrently.
	if err := c.Patch(ctx, instance,
		client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, err
	}
	return true, nil
}

// RemovePreDeleteFinalizer removes the reserved finalizer when preDelete is disabled
// or its Pods have been cleaned up.
func (c *HookControl) RemovePreDeleteFinalizer(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
) (bool, error) {
	if instance == nil || !controllerutil.ContainsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer) {
		return false, nil
	}
	base := instance.DeepCopy()
	controllerutil.RemoveFinalizer(instance, constants.RoleInstancePreDeleteFinalizer)
	if instance.Labels != nil {
		delete(instance.Labels, constants.RoleInstancePreDeleteGuardLabelKey)
	}
	// The optimistic lock keeps a plain merge patch from replacing the whole
	// finalizer array when another writer adds a finalizer concurrently.
	if err := c.Patch(ctx, instance,
		client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, err
	}
	return true, nil
}

// SyncRuntimeLabels removes stale protocol labels, mirrors current signal
// labels onto member Pods, and shrinks the key record only after both the
// RoleInstance label and all Pod mirrors are absent. A nil lifecycle means no
// hooks are configured, so every recorded protocol label is stale.
func (c *HookControl) SyncRuntimeLabels(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	lifecycle *workloadsv1alpha2.RoleInstanceLifecycle,
	pods []*v1.Pod,
) error {
	if instance == nil {
		return nil
	}
	recorded := recordedSignalKeys(instance)
	if len(recorded) == 0 {
		return nil
	}
	configured := activeSignals(HookState(instance), lifecycle)

	base := instance.DeepCopy()
	changed := false
	for key := range recorded {
		if value, active := configured[key]; active && value == instance.Labels[key] {
			continue
		}
		if _, exists := instance.Labels[key]; exists {
			delete(instance.Labels, key)
			changed = true
		}
	}
	if changed {
		if err := c.Patch(ctx, instance,
			client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
	}
	return c.mirrorSignalLabels(ctx, instance, pods)
}

func (c *HookControl) mirrorSignalLabels(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	pods []*v1.Pod,
) error {
	recorded := recordedSignalKeys(instance)
	if len(recorded) == 0 {
		return nil
	}

	remaining := make(map[string]struct{}, len(recorded))
	for key := range recorded {
		if _, exists := instance.Labels[key]; exists {
			remaining[key] = struct{}{}
		}
	}
	// A denied member must not prevent writable peers from seeing the signal.
	var failures []error
	for _, pod := range pods {
		if pod == nil {
			continue
		}
		labels := make(map[string]any)
		// A partially acknowledged key can be absent from the durable record
		// while its hook is still active. Repair visible Pod drift without
		// repeatedly patching keys that have already been cleared.
		for key := range activeSignals(HookState(instance), instance.Spec.Lifecycle) {
			if _, present := pod.Labels[key]; present {
				if _, exists := instance.Labels[key]; !exists {
					labels[key] = nil
				}
			}
		}
		for key := range recorded {
			value, exists := instance.Labels[key]
			if !exists {
				// RI acknowledgements can overtake the Pod watch. Explicitly
				// remove the key even if the cached Pod predates our last write.
				labels[key] = nil
			} else if old, present := pod.Labels[key]; !present || old != value {
				labels[key] = value
			}
		}
		if len(labels) == 0 {
			continue
		}
		// Only touch the signal keys. UID fences same-name replacements
		// without conflicting with unrelated kubelet status writes.
		data, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": pod.UID, "labels": labels}})
		if err != nil {
			return err
		}
		// Patch decodes a fresh object. Keep the status and revision snapshot
		// used for the hook decision intact until Scale and Update finish.
		if err := c.Patch(ctx, pod.DeepCopy(), client.RawPatch(types.MergePatchType, data)); err != nil {
			failures = append(failures, err)
			continue
		}
		for key := range labels {
			if value, exists := instance.Labels[key]; exists {
				if pod.Labels == nil {
					pod.Labels = make(map[string]string)
				}
				pod.Labels[key] = value
			} else {
				delete(pod.Labels, key)
			}
		}
	}

	// Keep the complete record until all mirrors are clean.
	if err := errors.Join(failures...); err != nil {
		return err
	}
	if len(remaining) == len(recorded) {
		return nil
	}

	base := instance.DeepCopy()
	if instance.Annotations == nil {
		instance.Annotations = make(map[string]string)
	}
	if len(remaining) == 0 {
		delete(instance.Annotations, constants.RoleInstanceLifecycleHookSignalLabelKeys)
	} else {
		instance.Annotations[constants.RoleInstanceLifecycleHookSignalLabelKeys] = formatSignalKeys(remaining)
	}
	return c.Patch(ctx, instance,
		client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// SyncAfterStatus runs after the status write succeeds. Until then the state
// proves that the transition was published, even after a fast acknowledgement.
func (c *HookControl) SyncAfterStatus(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	lifecycle *workloadsv1alpha2.RoleInstanceLifecycle,
	pods []*v1.Pod,
) error {
	if instance == nil || !MirrorsAfterStatus(instance) {
		return nil
	}
	if err := c.SyncRuntimeLabels(ctx, instance, lifecycle, pods); err != nil {
		return err
	}
	if HookState(instance) != constants.RoleInstanceHookStatePostReady || lifecycle == nil || !HookReleased(instance, lifecycle.PostReady) {
		return nil
	}
	return c.SetHookState(ctx, instance, "", pods)
}

func activeSignals(state constants.RoleInstanceLifecycleHookStateType, cfg *workloadsv1alpha2.RoleInstanceLifecycle) map[string]string {
	if cfg == nil {
		return nil
	}
	var hook *workloadsv1alpha2.RoleInstanceLifecycleHook
	switch state {
	case constants.RoleInstanceHookStatePreUpdate:
		hook = cfg.PreUpdate
	case constants.RoleInstanceHookStatePreRecover:
		hook = cfg.PreRecover
	case constants.RoleInstanceHookStatePreDelete:
		hook = cfg.PreDelete
	case constants.RoleInstanceHookStatePostReady:
		hook = cfg.PostReady
	}
	if hook == nil {
		return nil
	}
	return hook.SignalLabels
}

// transitionKeys keeps partially acknowledged keys through preemption.
// A Pod may have regained an old signal since the last cleanup, and after
// switching hooks the previous configuration can no longer identify it.
func transitionKeys(previous *workloadsv1alpha2.RoleInstance) map[string]struct{} {
	keys := recordedSignalKeys(previous)
	if len(keys) > 0 {
		for key := range activeSignals(HookState(previous), previous.Spec.Lifecycle) {
			if _, exists := previous.Labels[key]; !exists {
				keys[key] = struct{}{}
			}
		}
	}
	return keys
}

// MirrorsAfterStatus identifies operations whose Pod mirrors must never
// gate workload progress. Pending barriers still synchronize before release.
func MirrorsAfterStatus(instance *workloadsv1alpha2.RoleInstance) bool {
	state := HookState(instance)
	if state == "" {
		// A retired postReady has no state, but its cleanup record survives
		// configuration removal until every remaining mirror is clean.
		return instance.Annotations[constants.RoleInstanceLifecycleHookSignalLabelKeys] != ""
	}
	return state == constants.RoleInstanceHookStatePostReady || state == constants.RoleInstanceHookStateUpdating || state == constants.RoleInstanceHookStateRecovering
}

func recordedSignalKeys(instance *workloadsv1alpha2.RoleInstance) map[string]struct{} {
	out := make(map[string]struct{})
	if instance == nil || instance.Annotations == nil {
		return out
	}
	value := instance.Annotations[constants.RoleInstanceLifecycleHookSignalLabelKeys]
	if value == "" {
		return out
	}
	for key := range strings.SplitSeq(value, ",") {
		if key != "" {
			out[key] = struct{}{}
		}
	}
	return out
}

func unionSignalKeys(left map[string]struct{}, labels map[string]string) map[string]struct{} {
	out := make(map[string]struct{}, len(left)+len(labels))
	maps.Copy(out, left)
	for key := range labels {
		out[key] = struct{}{}
	}
	return out
}

func formatSignalKeys(keys map[string]struct{}) string {
	if len(keys) == 0 {
		return ""
	}
	sorted := make([]string, 0, len(keys))
	for key := range keys {
		sorted = append(sorted, key)
	}
	slices.Sort(sorted)
	return strings.Join(sorted, ",")
}
