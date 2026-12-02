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

package podcache

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/rbgs/api/workloads/constants"
)

func gatherMetricValue(t *testing.T, reg prometheus.Gatherer, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if matchLabels(m.GetLabel(), labels) {
				switch mf.GetType() {
				case dto.MetricType_GAUGE:
					return m.GetGauge().GetValue(), true
				case dto.MetricType_COUNTER:
					return m.GetCounter().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

func matchLabels(got []*dto.LabelPair, want map[string]string) bool {
	if len(got) != len(want) {
		return false
	}
	for _, lp := range got {
		if v, ok := want[lp.GetName()]; !ok || v != lp.GetValue() {
			return false
		}
	}
	return true
}

func TestDefaultMetricsRegistered(t *testing.T) {
	// DefaultMetrics is registered in init() on controller-runtime's registry.
	// Attempting to register it again must fail with AlreadyRegisteredError.
	err := ctrlmetrics.Registry.Register(DefaultMetrics())
	require.Error(t, err)
	var already prometheus.AlreadyRegisteredError
	require.ErrorAs(t, err, &already)
}

func TestMetricsFilteredLifecycle(t *testing.T) {
	m := NewMetrics()
	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(m))

	var opts cache.Options
	require.NoError(t, ConfigureWithMetrics(&opts, ScopeFiltered, m))

	// Scope gauge is set to 1 for filtered and absent for all.
	v, ok := gatherMetricValue(t, reg, "rbg_pod_cache_scope", map[string]string{"scope": ScopeFiltered})
	require.True(t, ok)
	require.Equal(t, float64(1), v)
	_, ok = gatherMetricValue(t, reg, "rbg_pod_cache_scope", map[string]string{"scope": ScopeAll})
	require.False(t, ok)

	// Counters are initialized to 0.
	for _, res := range []string{FormWhole, FormStub} {
		v, ok := gatherMetricValue(t, reg, "rbg_pod_cache_transform_total", map[string]string{"result": res})
		require.True(t, ok)
		require.Equal(t, float64(0), v)
	}
	for _, method := range []string{ListMethodCache, ListMethodNoDeepCopy} {
		v, ok := gatherMetricValue(t, reg, "rbg_pod_cache_stub_reads_total", map[string]string{"method": method})
		require.True(t, ok)
		require.Equal(t, float64(0), v)
	}

	// Initial sync gauge is absent before informer sync completes.
	_, ok = gatherMetricValue(t, reg, "rbg_pod_cache_initial_sync_seconds", nil)
	require.False(t, ok)

	// Run an informer backed by a fake ListWatch with 1 admitted Pod and 2 unrelated Pods.
	initial := &corev1.PodList{
		ListMeta: metav1.ListMeta{ResourceVersion: "1"},
		Items: []corev1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Name: "admitted", Namespace: "ns", ResourceVersion: "1", Labels: map[string]string{constants.ManagedLabelKey: constants.ManagedLabelValue}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "unrelated-1", Namespace: "ns", ResourceVersion: "1"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "unrelated-2", Namespace: "ns", ResourceVersion: "1"}},
		},
	}
	fakeWatch := watch.NewRaceFreeFake()
	lw := &toolscache.ListWatch{
		ListWithContextFunc: func(_ context.Context, _ metav1.ListOptions) (runtime.Object, error) {
			return initial.DeepCopy(), nil
		},
		WatchFuncWithContext: func(_ context.Context, _ metav1.ListOptions) (watch.Interface, error) {
			return fakeWatch, nil
		},
	}

	inf := opts.NewInformer(lw, &corev1.Pod{}, 0, nil)
	var podTransform toolscache.TransformFunc
	for key, cfg := range opts.ByObject {
		if _, isPod := key.(*corev1.Pod); isPod {
			podTransform = cfg.Transform
		}
	}
	require.NotNil(t, podTransform)
	require.NoError(t, inf.SetTransform(podTransform))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); inf.RunWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("informer did not stop")
		}
	})

	require.Eventually(t, inf.HasSynced, 5*time.Second, time.Millisecond)

	// Initial sync duration is recorded once synced.
	syncSec, ok := gatherMetricValue(t, reg, "rbg_pod_cache_initial_sync_seconds", nil)
	require.True(t, ok)
	require.GreaterOrEqual(t, syncSec, float64(0))

	// Objects gauge reflects 1 whole and 2 stubs.
	wholeCount, ok := gatherMetricValue(t, reg, "rbg_pod_cache_objects", map[string]string{"form": FormWhole})
	require.True(t, ok)
	require.Equal(t, float64(1), wholeCount)
	stubCount, ok := gatherMetricValue(t, reg, "rbg_pod_cache_objects", map[string]string{"form": FormStub})
	require.True(t, ok)
	require.Equal(t, float64(2), stubCount)

	// Transform counter reflects exactly 1 whole and 2 stubs from the initial List.
	wholeTransforms, ok := gatherMetricValue(t, reg, "rbg_pod_cache_transform_total", map[string]string{"result": FormWhole})
	require.True(t, ok)
	require.Equal(t, float64(1), wholeTransforms)
	stubTransforms, ok := gatherMetricValue(t, reg, "rbg_pod_cache_transform_total", map[string]string{"result": FormStub})
	require.True(t, ok)
	require.Equal(t, float64(2), stubTransforms)

	// Watch event: promote unrelated-1 to admitted; must count ONCE (no double counting).
	fakeWatch.Modify(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "unrelated-1",
			Namespace:       "ns",
			ResourceVersion: "2",
			Labels:          map[string]string{constants.GroupNameLabelKey: "g"},
		},
		Spec: corev1.PodSpec{NodeName: "n1"},
	})
	require.Eventually(t, func() bool {
		w, _ := gatherMetricValue(t, reg, "rbg_pod_cache_objects", map[string]string{"form": FormWhole})
		s, _ := gatherMetricValue(t, reg, "rbg_pod_cache_objects", map[string]string{"form": FormStub})
		return w == 2 && s == 1
	}, 5*time.Second, 10*time.Millisecond)

	wholeTransforms, _ = gatherMetricValue(t, reg, "rbg_pod_cache_transform_total", map[string]string{"result": FormWhole})
	stubTransforms, _ = gatherMetricValue(t, reg, "rbg_pod_cache_transform_total", map[string]string{"result": FormStub})
	require.Equal(t, float64(2), wholeTransforms)
	require.Equal(t, float64(2), stubTransforms)

	// ObserveListedPods counts every stub in a filtered-scope List result.
	m.ObserveListedPods(&corev1.PodList{
		Items: []corev1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Name: "admitted", Labels: map[string]string{constants.GroupNameLabelKey: "g"}}},
		},
	}, ListMethodCache)
	v, _ = gatherMetricValue(t, reg, "rbg_pod_cache_stub_reads_total", map[string]string{"method": ListMethodCache})
	require.Equal(t, float64(0), v)

	m.ObserveListedPods(&corev1.PodList{
		Items: []corev1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Name: "admitted", Labels: map[string]string{constants.GroupNameLabelKey: "g"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "stub-1"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "stub-2"}},
		},
	}, ListMethodCache)
	v, _ = gatherMetricValue(t, reg, "rbg_pod_cache_stub_reads_total", map[string]string{"method": ListMethodCache})
	require.Equal(t, float64(2), v)

	m.ObserveListedPods(&corev1.PodList{
		Items: []corev1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Name: "stub-1"}},
		},
	}, ListMethodNoDeepCopy)
	v, _ = gatherMetricValue(t, reg, "rbg_pod_cache_stub_reads_total", map[string]string{"method": ListMethodNoDeepCopy})
	require.Equal(t, float64(1), v)
}

func TestMetricsScopeAll(t *testing.T) {
	m := NewMetrics()
	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(m))

	var opts cache.Options
	require.NoError(t, ConfigureWithMetrics(&opts, ScopeAll, m))

	v, ok := gatherMetricValue(t, reg, "rbg_pod_cache_scope", map[string]string{"scope": ScopeAll})
	require.True(t, ok)
	require.Equal(t, float64(1), v)

	initial := &corev1.PodList{
		ListMeta: metav1.ListMeta{ResourceVersion: "1"},
		Items: []corev1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "ns", ResourceVersion: "1"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "admitted", Namespace: "ns", ResourceVersion: "1", Labels: map[string]string{constants.GroupNameLabelKey: "g"}}},
		},
	}
	lw := &toolscache.ListWatch{
		ListWithContextFunc: func(_ context.Context, _ metav1.ListOptions) (runtime.Object, error) {
			return initial.DeepCopy(), nil
		},
		WatchFuncWithContext: func(_ context.Context, _ metav1.ListOptions) (watch.Interface, error) {
			return watch.NewRaceFreeFake(), nil
		},
	}

	inf := opts.NewInformer(lw, &corev1.Pod{}, 0, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); inf.RunWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(t, inf.HasSynced, 5*time.Second, time.Millisecond)

	// In ScopeAll, every cached Pod is whole and stub count is 0.
	wholeCount, ok := gatherMetricValue(t, reg, "rbg_pod_cache_objects", map[string]string{"form": FormWhole})
	require.True(t, ok)
	require.Equal(t, float64(2), wholeCount)
	stubCount, ok := gatherMetricValue(t, reg, "rbg_pod_cache_objects", map[string]string{"form": FormStub})
	require.True(t, ok)
	require.Equal(t, float64(0), stubCount)

	// Initial sync duration is also recorded in ScopeAll.
	syncSec, ok := gatherMetricValue(t, reg, "rbg_pod_cache_initial_sync_seconds", nil)
	require.True(t, ok)
	require.GreaterOrEqual(t, syncSec, float64(0))

	// ObserveListedPods does not count stubs in ScopeAll because pods are stored whole.
	m.ObserveListedPods(&corev1.PodList{
		Items: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "unrelated"}}},
	}, ListMethodCache)
	v, _ = gatherMetricValue(t, reg, "rbg_pod_cache_stub_reads_total", map[string]string{"method": ListMethodCache})
	require.Equal(t, float64(0), v)
}

func TestConfigureErrorDoesNotMutateMetrics(t *testing.T) {
	m := NewMetrics()
	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(m))

	var opts cache.Options
	require.NoError(t, ConfigureWithMetrics(&opts, ScopeAll, m))

	conflictOpts := cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {Transform: cache.TransformStripManagedFields()},
		},
	}
	require.Error(t, ConfigureWithMetrics(&conflictOpts, ScopeFiltered, m))

	// Scope remains ScopeAll.
	v, ok := gatherMetricValue(t, reg, "rbg_pod_cache_scope", map[string]string{"scope": ScopeAll})
	require.True(t, ok)
	require.Equal(t, float64(1), v)
	_, ok = gatherMetricValue(t, reg, "rbg_pod_cache_scope", map[string]string{"scope": ScopeFiltered})
	require.False(t, ok)
}
