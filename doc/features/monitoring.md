# Monitoring

## Prerequisites

- A Kubernetes cluster with version >= 1.28 is Required, or it will behave unexpected.
- Add the label `alibabacloud.com/inference-workload=xxx` for RBG instances

## Usage

1. Collect inference engine monitoring metrics

   The PodMonitor configuration is available in the deprecated examples for reference:
   
   ```bash
   kubectl apply -f examples/deprecated/v1alpha1/monitoring/podmonitor.yaml
   ```

2. Access the monitoring interfaces
   
   Install Prometheus and Grafana following the [SGLang monitoring documentation](https://github.com/sgl-project/sglang/blob/main/examples/monitoring/README.md).

   - Grafana: `http://localhost:3000`
   - Prometheus: `http://localhost:9090`

   If you have an existing Prometheus instance, import the corresponding Grafana dashboard using the provided [SGLang Grafana JSON](https://github.com/sgl-project/sglang/blob/main/examples/monitoring/grafana/dashboards/json/sglang-dashboard.json).

## Metrics

SGLang and vLLM expose Prometheus metrics that can be scraped:

- **SGLang**: Metrics on port 9090 (request latency, token throughput, GPU utilization)
- **vLLM**: Metrics on port 8000 (similar metrics via `/metrics` endpoint)

Configure the PodMonitor to scrape these endpoints from RBG pods.

## Controller metrics

The RBG controller serves its own controller-runtime metrics (reconciles, work queues, API client requests and webhooks) and RBG-specific metrics on an authenticated HTTPS endpoint. [`integration/prometheus`](../../integration/prometheus/README.md) has a Prometheus scrape config for it, the RBAC that scrape needs, and a Grafana dashboard.

### Pod cache metrics (KEP-284)

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `rbg_pod_cache_scope` | gauge | `scope` (`all`, `filtered`) | Active Pod cache scope, set to `1` for the configured mode |
| `rbg_pod_cache_objects` | gauge | `form` (`whole`, `stub`) | Current number of cached Pods stored whole or as metadata stubs |
| `rbg_pod_cache_transform_total` | counter | `result` (`whole`, `stub`) | Cumulative Pod cache transform decisions by result |
| `rbg_pod_cache_stub_reads_total` | counter | `method` (`list`, `no_deepcopy_list`) | Cumulative Pod metadata stubs returned by cached `List` calls; should stay `0` (non-zero means stubs were surfaced to a reader, e.g. an unscoped or unrelated-pod-matching List) |
| `rbg_pod_cache_initial_sync_seconds` | gauge | — | Duration in seconds of the Pod informer's initial cache sync |

The Grafana dashboard in [`integration/prometheus`](../../integration/prometheus/README.md) shows them in its Pod Cache row.
