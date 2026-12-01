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
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	FormWhole = "whole"
	FormStub  = "stub"

	ListMethodCache      = "list"
	ListMethodNoDeepCopy = "no_deepcopy_list"
)

var defaultMetrics = NewMetrics()

func init() {
	ctrlmetrics.Registry.MustRegister(defaultMetrics)
}

// DefaultMetrics returns the process-wide Pod cache metrics collector registered
// on controller-runtime's Prometheus registry.
func DefaultMetrics() *Metrics {
	return defaultMetrics
}

// Metrics exposes the KEP-284 Pod cache Prometheus metrics.
type Metrics struct {
	scopeGauge      *prometheus.GaugeVec
	objectsDesc     *prometheus.Desc
	transformTotal  *prometheus.CounterVec
	stubReadsTotal  *prometheus.CounterVec
	initialSyncDesc *prometheus.Desc

	mu                  sync.RWMutex
	scope               string
	podStores           []toolscache.Store
	initialSyncRecorded bool
	initialSyncSeconds  float64
}

// NewMetrics creates an unregistered Metrics collector.
func NewMetrics() *Metrics {
	return &Metrics{
		scopeGauge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "rbg_pod_cache_scope",
			Help: "Configured Pod cache scope (all or filtered), set to 1 for the active scope.",
		}, []string{"scope"}),
		objectsDesc: prometheus.NewDesc(
			"rbg_pod_cache_objects",
			"Current number of Pods stored in the Pod cache by form (whole or stub).",
			[]string{"form"}, nil,
		),
		transformTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rbg_pod_cache_transform_total",
			Help: "Total number of Pod cache transform decisions by result (whole or stub).",
		}, []string{"result"}),
		stubReadsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rbg_pod_cache_stub_reads_total",
			Help: "Total number of Pod metadata stubs returned by cached Pod List calls, by list method.",
		}, []string{"method"}),
		initialSyncDesc: prometheus.NewDesc(
			"rbg_pod_cache_initial_sync_seconds",
			"Duration in seconds of the Pod informer's initial cache sync.",
			nil, nil,
		),
	}
}

// Describe implements prometheus.Collector.
func (m *Metrics) Describe(ch chan<- *prometheus.Desc) {
	m.scopeGauge.Describe(ch)
	ch <- m.objectsDesc
	m.transformTotal.Describe(ch)
	m.stubReadsTotal.Describe(ch)
	ch <- m.initialSyncDesc
}

// Collect implements prometheus.Collector.
func (m *Metrics) Collect(ch chan<- prometheus.Metric) {
	m.scopeGauge.Collect(ch)
	m.transformTotal.Collect(ch)
	m.stubReadsTotal.Collect(ch)

	m.mu.RLock()
	scope := m.scope
	stores := append([]toolscache.Store(nil), m.podStores...)
	synced := m.initialSyncRecorded
	syncSeconds := m.initialSyncSeconds
	m.mu.RUnlock()

	if scope != "" {
		var whole, stubs int
		for _, store := range stores {
			for _, obj := range store.List() {
				pod, ok := obj.(*corev1.Pod)
				if !ok || pod == nil {
					continue
				}
				if scope == ScopeFiltered && !Admitted(pod) {
					stubs++
				} else {
					whole++
				}
			}
		}
		ch <- prometheus.MustNewConstMetric(m.objectsDesc, prometheus.GaugeValue, float64(whole), FormWhole)
		ch <- prometheus.MustNewConstMetric(m.objectsDesc, prometheus.GaugeValue, float64(stubs), FormStub)
	}

	if synced {
		ch <- prometheus.MustNewConstMetric(m.initialSyncDesc, prometheus.GaugeValue, syncSeconds)
	}
}

// SetScope records the active Pod cache scope and initializes zero-valued
// counter series for fixed label values.
func (m *Metrics) SetScope(scope string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.scope = scope
	m.podStores = nil
	m.initialSyncRecorded = false
	m.initialSyncSeconds = 0
	m.mu.Unlock()

	m.scopeGauge.Reset()
	m.scopeGauge.WithLabelValues(scope).Set(1)
	m.transformTotal.WithLabelValues(FormWhole)
	m.transformTotal.WithLabelValues(FormStub)
	m.stubReadsTotal.WithLabelValues(ListMethodCache)
	m.stubReadsTotal.WithLabelValues(ListMethodNoDeepCopy)
}

func (m *Metrics) registerPodStore(store toolscache.Store) {
	if m == nil || store == nil {
		return
	}
	m.mu.Lock()
	m.podStores = append(m.podStores, store)
	m.mu.Unlock()
}

func (m *Metrics) recordTransform(admitted bool) {
	if m == nil {
		return
	}
	if admitted {
		m.transformTotal.WithLabelValues(FormWhole).Inc()
	} else {
		m.transformTotal.WithLabelValues(FormStub).Inc()
	}
}

func (m *Metrics) recordInitialSync(d time.Duration) {
	if m == nil {
		return
	}
	secs := d.Seconds()
	if secs < 0 {
		secs = 0
	}
	m.mu.Lock()
	if !m.initialSyncRecorded || secs > m.initialSyncSeconds {
		m.initialSyncRecorded = true
		m.initialSyncSeconds = secs
	}
	m.mu.Unlock()
}

// ObserveListedPods counts Pod metadata stubs returned by a cached Pod List
// when filtered scope is active.
func (m *Metrics) ObserveListedPods(list any, method string) {
	if m == nil {
		return
	}
	m.mu.RLock()
	filtered := m.scope == ScopeFiltered
	m.mu.RUnlock()
	if !filtered {
		return
	}
	podList, ok := list.(*corev1.PodList)
	if !ok || podList == nil {
		return
	}
	var stubs int
	for i := range podList.Items {
		if !Admitted(&podList.Items[i]) {
			stubs++
		}
	}
	if stubs > 0 {
		m.stubReadsTotal.WithLabelValues(method).Add(float64(stubs))
	}
}
