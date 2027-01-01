# Port Allocation and Service Discovery

## Overview

In distributed inference services, multiple roles and components need to communicate with each other. RBG provides a three-layer service discovery mechanism, covering different scenarios from simple to complex:

- **Layer 1: Headless Service + DNS**
  - Automatically creates Headless Services
  - Each Pod has a stable DNS name
  - Use case: Fixed ports, known topology
- **Layer 2: Environment Variables + ConfigMap**
  - Controller automatically injects environment variables (role name, index, leader address, etc.)
  - Automatically generates a global ConfigMap (address and port topology for all roles)
  - ConfigMap mounted at `/etc/rbg/config.yaml`
  - Use case: Runtime cluster topology retrieval
- **Layer 3: Port Allocation + Component Discovery**
  - Dynamic port allocation (avoids port conflicts in hostNetwork scenarios)
  - Component discovery annotation (component-discovery) to obtain addresses and ports of other components
  - Use case: CustomComponentsPattern + hostNetwork + RDMA scenarios

## Prerequisites

+ Kubernetes cluster version >= 1.24
+ RBG Controller installed (see [Installation Guide](https://github.com/sgl-project/rbg))
+ Port allocation feature requires enabling `--enable-port-allocator` (disabled by default)

---

## Layer 1: Headless Service and DNS Service Discovery

### Automatically Created Headless Service

RBG Controller automatically creates a Headless Service (`ClusterIP: None`) for each role, with the naming convention:

```plain
s-{rbgName}-{roleName}
```

For example, if the RBG is named `pd-inference` and the role is named `prefill`, the automatically created Service is named `s-pd-inference-prefill`.

Headless Service configuration:

| Property | Value | Description |
| --- | --- | --- |
| `clusterIP` | `None` | Headless, no virtual IP assigned |
| `publishNotReadyAddresses` | `true` | Publishes DNS records even when Pods are not ready |
| `selector` | `rbg.workloads.x-k8s.io/group-name: <rbgName>, rbg.workloads.x-k8s.io/role-name: <roleName>` | Automatically matches all Pods of the role |


### Pod DNS Naming Convention

Each Pod receives a stable DNS name through the Headless Service:

```plain
{rbgName}-{roleName}-{index}.{serviceName}.{namespace}.svc.cluster.local
```

Examples:

```plain
# The 0th Pod of the Prefill role
pd-inference-prefill-0.s-pd-inference-prefill.default.svc.cluster.local

# The 2nd Pod of the Decode role
pd-inference-decode-2.s-pd-inference-decode.default.svc.cluster.local
```

### Usage

Pods can directly access Pods of other roles via DNS names, without manually configuring Services or IP addresses:

```yaml
# Access the 0th Prefill instance from a Decode Pod
containers:
  - name: engine
    env:
      - name: PREFILL_ADDR
        value: "pd-inference-prefill-0.s-pd-inference-prefill.default.svc.cluster.local:8000"
```

> **Note**: The `{index}` in the DNS name is the Pod's ordinal index (starting from 0). In StatefulSet and RoleInstanceSet modes, Pod names are stable, and DNS addresses remain unchanged after Pod recreation.
>
> **Note**: A RoleInstanceSet role using `leaderWorkerPattern` defaults to `sharedServiceSelection: LeaderOnly`, so only the Leader Pod gets a DNS name. To give Worker Pods DNS names as well, set `sharedServiceSelection: All` explicitly (each component then gets a `serviceName`). Note that switching this policy changes the Pod hostname/subdomain (immutable fields) and triggers a rolling replacement of the role.
>

---

## Layer 2: Environment Variables and ConfigMap

### Automatically Injected Environment Variables

Controller automatically injects the following environment variables into each Pod, allowing inference engines to obtain their own role information and cluster topology at runtime:

#### Basic Variables (All Roles)
| Variable | Value | Description |
| --- | --- | --- |
| `RBG_GROUP_NAME` | RBG name | Name of the owning RoleBasedGroup |
| `RBG_ROLE_NAME` | Role name | Name of the role the current Pod belongs to |


#### Stateful Roles (StatefulSet / LeaderWorkerSet / RoleInstanceSet)
| Variable | Value | Source |
| --- | --- | --- |
| `RBG_ROLE_INDEX` | Pod ordinal index | Downward API (StatefulSet: `pod-index` label, RoleInstanceSet: `role-instance-index` label) |


#### RoleInstanceSet-Specific Variables
| Variable | Value | Source |
| --- | --- | --- |
| `RBG_ROLE_INSTANCE_NAME` | RoleInstance name | Downward API (`role-instance-name` label) |
| `RBG_COMPONENT_NAME` | Component name | Downward API (`component-name` label) |
| `RBG_COMPONENT_INDEX` | Component index | Downward API (`component-id` label) |


#### LeaderWorkerPattern-Specific Variables
| Variable | Value | Description |
| --- | --- | --- |
| `RBG_LWP_LEADER_ADDRESS` | Leader Pod DNS address | The RoleInstance controller sets `{instanceName}-0.{leaderServiceName}.{namespace}` at Pod creation |
| `RBG_LWP_WORKER_INDEX` | Current Worker index | Downward API (`component-index` label) |
| `RBG_LWP_GROUP_SIZE` | Total Pods in group | Downward API (`component-size` label) |

Leader and worker Pods both use the leader's Service name. New RoleInstanceSet templates omit `RBG_LWP_LEADER_ADDRESS`. Existing templates retain their placeholder on upgrade to avoid a rollout. New and replacement Pods receive the literal address. Running Pods keep their existing environment. Downgrading may trigger a rollout if the older controller adds the placeholder to new templates.

> **Note**: Size-related environment variables (such as `RBG_LWP_GROUP_SIZE`) change during scaling, but Controller intentionally does not inject these variables in non-LWP scenarios to avoid triggering Pod recreation when replica counts change.
>

### ConfigMap Cluster Topology

Controller automatically creates an RBG-level ConfigMap (with the same name as the RBG) containing address and port information for all roles. The ConfigMap is automatically mounted into every Stateful role's Pods.

#### ConfigMap Structure
```yaml
# ConfigMap: pd-inference (key: config.yaml)
group:
  name: pd-inference
  size: 2
  roles:
    - prefill
    - decode
roles:
  prefill:
    size: 2
    instances:
      - address: pd-inference-prefill-0.s-pd-inference-prefill
        ports:
          http: 8000
      - address: pd-inference-prefill-1.s-pd-inference-prefill
        ports:
          http: 8000
  decode:
    size: 4
    instances:
      - address: pd-inference-decode-0.s-pd-inference-decode
        ports:
          http: 8000
      - address: pd-inference-decode-1.s-pd-inference-decode
        ports:
          http: 8000
      - address: pd-inference-decode-2.s-pd-inference-decode
        ports:
          http: 8000
      - address: pd-inference-decode-3.s-pd-inference-decode
        ports:
          http: 8000
```

RBG also supports a compact, versioned form. The controller records the
selected version in the RBG annotation
`rbg.workloads.x-k8s.io/discovery-config-version`. Existing RBGs without the
annotation continue to use the v1alpha1 form above; new RBGs default to v1.

```yaml
# Compact v1 content
apiVersion: v1
group: pd-inference
roles:
  - name: prefill
    members: 2
    ports:
      http: 8000
    components:
      - name: prefill
        size: 1
        base: "pd-inference-prefill-{roleIndex}.s-pd-inference-prefill"
  - name: decode
    members: 4
    ports:
      http: 8000
    components:
      - name: decode
        size: 1
        base: "pd-inference-decode-{roleIndex}.s-pd-inference-decode"
```

#### Address Formats by Pattern

The example above uses `standalonePattern` (one address per replica). With multi-pod patterns, the Controller expands every Pod into its own `instances` entry, and `roles.<role>.size` becomes the number of address entries (not the role's replica count):

| Pattern | Address Format | Description |
| --- | --- | --- |
| `standalonePattern` | `{rbgName}-{roleName}-{i}.{svcName}` | One address per replica |
| `leaderWorkerPattern` (RoleInstanceSet, the default workload) | Leader: `{rbgName}-{roleName}-{i}-0.{svcName}`; workers: `{rbgName}-{roleName}-{i}-{k}.{svcName}` (`k` = 1 … size-1) | One address per Pod of instance `i`; entry count = `replicas × size` |
| `leaderWorkerPattern` (LeaderWorkerSet workload) | `{rbgName}-{roleName}-{n}.{svcName}` (`n` = `i × size` … `i × size + size - 1`) | Uses the LWS global Pod ordinals |
| `customComponentsPattern` | `{rbgName}-{roleName}-{i}-{component}-{j}.{svcName}` | One address per Pod of each component; an explicit component `serviceName` overrides the shared Headless Service as the subdomain |

> **Note**: LeaderWorkerSet workloads follow the upstream LWS Pod naming convention — the leader is `{rbgName}-{roleName}-{leaderIndex}` and workers are `{rbgName}-{roleName}-{leaderIndex}-{workerIndex}` — which does not match the ConfigMap address format in the row above. These ConfigMap entries for LWS roles therefore cannot currently be used for per-Pod DNS discovery; they only reflect the ConfigMap's current output.

Here `{svcName}` is the role's Headless Service (`s-{rbgName}-{roleName}`), `{i}` is the RoleInstance ordinal, and `{k}`/`{j}` are Pod ordinals within the component. Example with `leaderWorkerPattern` (`replicas: 2`, `size: 2`, `servicePorts: http:8000`):

```yaml
roles:
  backend:
    size: 4
    instances:
      - address: pd-inference-backend-0-0.s-pd-inference-backend
        ports:
          http: 8000
      - address: pd-inference-backend-0-1.s-pd-inference-backend
        ports:
          http: 8000
      - address: pd-inference-backend-1-0.s-pd-inference-backend
        ports:
          http: 8000
      - address: pd-inference-backend-1-1.s-pd-inference-backend
        ports:
          http: 8000
```

> **Note**: A RoleInstanceSet role using `leaderWorkerPattern` defaults to `sharedServiceSelection: LeaderOnly`, so only the Leader Pod has a DNS identity: worker addresses are still written to the ConfigMap but do not resolve through cluster DNS; set `sharedServiceSelection: All` to make worker addresses resolvable. Other workload types (such as LeaderWorkerSet) resolve `sharedServiceSelection` to `All`, so their Worker Pods have DNS identities by default.

#### ConfigMap Mount Configuration

| Property | Value | Description |
| --- | --- | --- |
| Volume name | `rbg-cluster-config` | Automatically injected Volume |
| Mount path | `/etc/rbg` | Automatically mounted in all containers |
| File name | `config.yaml` | ConfigMap key |
| Permissions | Read-only | Pods cannot modify |


Inference engines can directly read `/etc/rbg/config.yaml` to obtain the entire cluster's topology information:

```python
# Inference engine code example: reading cluster topology in both versions
import yaml

with open("/etc/rbg/config.yaml") as f:
    config = yaml.safe_load(f)

# Normalize the two supported versions
api_version = config.get("apiVersion", "v1alpha1")
if api_version == "v1alpha1":
    roles = config["roles"]
elif api_version == "v1":
    roles = {role["name"]: role for role in config["roles"]}
else:
    raise ValueError(f"unsupported discovery apiVersion: {api_version}")

def parse_ranges(value):
    ranges = []
    if not value:
        return ranges
    for entry in value.split(","):
        if "-" in entry:
            start, end = map(int, entry.split("-"))
        else:
            start = end = int(entry)
        ranges.append((start, end))
    return sorted(ranges)

def selected_members(count, ranges):
    members = []
    ordinal = 0
    while len(members) < count:
        covering = None
        for start, end in ranges:
            if start <= ordinal <= end:
                covering = (start, end)
                break
        if covering:
            ordinal = covering[1] + 1
        else:
            members.append(ordinal)
            ordinal += 1
    return members

def expand_v1_role(role):
    instances = []
    for member in selected_members(
        role["members"], parse_ranges(role.get("excludedOrdinals", ""))
    ):
        for component in role["components"]:
            base = component["base"]
            offset = component.get("offset", 0)
            for index in range(component["size"]):
                address = base.replace(
                    "{roleIndex}", str(member)
                ).replace(
                    "{componentIndex}", str(offset + index)
                )
                instances.append({"address": address, "ports": role.get("ports", {})})
    return instances

# Get all Prefill instance addresses
prefill = roles["prefill"]
prefill_instances = (
    prefill["instances"]
    if api_version == "v1alpha1"
    else expand_v1_role(prefill)
)
for inst in prefill_instances:
    print(f"Prefill: {inst['address']}:{inst['ports']['http']}")

decode = roles["decode"]
decode_instances = (
    decode["instances"]
    if api_version == "v1alpha1"
    else expand_v1_role(decode)
)
for inst in decode_instances:
    print(f"Decode: {inst['address']}:{inst['ports']['http']}")
```

#### Port Information Source

Port information in the ConfigMap comes from the `servicePorts` definition in the role Spec:

```yaml
spec:
  roles:
    - name: prefill
      replicas: 2
      servicePorts:
        - name: http
          port: 8000
          protocol: TCP
      standalonePattern:
        template:
          spec:
            containers:
              - name: engine
                image: lmsysorg/sglang:v0.5.9
                ports:
                  - containerPort: 8000
```

Port names are converted to lowercase with `-` replaced by `_` (e.g., `http-api` → `http_api`). Unnamed ports use the `port{number}` format (e.g., `port8000`).

> **Note**: The ConfigMap is automatically maintained by the Controller. When role replica counts change (scaling) or ServicePorts are modified, the ConfigMap updates automatically. Since the ConfigMap is mounted as a Volume, files inside Pods are automatically synced by kubelet without requiring Pod restart.
>

---

## Layer 3: Port Allocation and Component Discovery

### Background: Why Dynamic Port Allocation Is Needed

In RDMA inference scenarios using `hostNetwork: true`, multiple Pods on the same node share the host's network namespace. If two Pods' containers listen on the same port, a port conflict occurs.

```plain
┌──────────────────────────────────────────────────────────────────┐
│  hostNetwork Port Conflict Problem                                │
│                                                                  │
│  Node A                                                          │
│  ┌──────────────────────────────────────────────────────┐        │
│  │  Prefill Pod-0        Prefill Pod-1                  │        │
│  │  containerPort: 8000   containerPort: 8000  ← Conflict! │     │
│  │                                                      │        │
│  │  Shared host network namespace → cannot bind same port│        │
│  └──────────────────────────────────────────────────────┘        │
│                                                                  │
│  Solution: RBG dynamically allocates different ports per Pod      │
│  ┌──────────────────────────────────────────────────────┐        │
│  │  Prefill Pod-0        Prefill Pod-1                  │        │
│  │  Allocated: 30001      Allocated: 30002              │        │
│  │  Injected env: PORT=30001  PORT=30002                │        │
│  └──────────────────────────────────────────────────────┘        │
└──────────────────────────────────────────────────────────────────┘
```

### Enabling the Port Allocator

The port allocation feature is disabled by default and must be enabled via Controller startup parameters:

```bash
# Controller startup parameters
--enable-port-allocator=true     # Enable port allocation
--port-allocate-strategy=random  # Allocation strategy (currently only random is supported)
--start-port=30000               # Port range start value
--port-range=5000                # Port range size (30000~34999)
```

Helm deployment configuration:

```yaml
# values.yaml
controller:
  features:
    portAllocator:
      enabled: true
      strategy: random
      startPort: 30000
      portRange: 5000
```

### Port Scopes

Port allocation supports two scopes, controlled by the `scope` parameter:

| Scope | Description | Use Case |
| --- | --- | --- |
| `PodScoped` | Each Pod receives an independent port value | Multiple Pods of the same component need different ports (hostNetwork scenarios) |
| `RoleScoped` | All replicas of the same component in a RoleInstanceSet share a port value | Role exposes a unified port externally (inter-component communication) |

Omitting `scope` selects `PodScoped`. With allocation enabled, both directly created and RBG-managed RoleInstanceSets save shared ports in their own annotations. If a worker already has `worker.http=31001`, adding a shared RPC port creates `worker.rpc` and keeps HTTP on 31001.

During a partitioned rollout, the controller maintains the shared ports declared by both the target template and the older template still used for replacements. If the set loses an assignment or its value is invalid, the controller first looks for consistent values on RoleInstances that still declare the port. If none remain, it can recover the assignment from the older template’s `ControllerRevision`.

Distinct shared port names on one component must use different port numbers. To share one port across environment variables, use the same allocation name. If assignments conflict or the pool is exhausted, check the set’s `Progressing` condition. In-place updates already underway can finish while allocation is blocked. A set with a single stable revision can scale down if the retained instances are available and no replacement is needed. The controller continues to count ready replicas and retries after correction. Repairing annotations leaves running Pods in place. New environment variables and container ports take effect when Pods are created.

With `RecreatePod`, changing the port allocator annotation replaces the RoleInstance and its Pods. When the configuration is unchanged, a missing or invalid assignment on the RoleInstance blocks a Pod-affecting spec move until corrected. Under `InPlaceIfPossible`, an allocator edit alone does not force replacement or trigger this reuse check.

### Configuring Port Allocation

Port allocation is configured via the component-level annotation `rolebasedgroup.workloads.x-k8s.io/port-allocator`, with a JSON-formatted value:

```yaml
customComponentsPattern:
  components:
    - name: worker
      size: 2
      annotations:
        rolebasedgroup.workloads.x-k8s.io/port-allocator: |
          {
            "allocations": [
              {
                "name": "worker-grpc",
                "env": "WORKER_GRPC_PORT",
                "scope": "PodScoped"
              }
            ]
          }
```

#### allocations Parameter Reference
| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | Yes | Logical port name, used for reference by other components |
| `env` | string | Yes | Environment variable name injected into containers |
| `scope` | string | No | Scope: `PodScoped` (default) or `RoleScoped` |
| `protocol` | string | No | Container port protocol: `TCP` (default), `UDP`, or `SCTP` |
| `annotationKey` | string | No | Additionally inject into Pod annotation with this key (optional) |


### Referencing Ports from Other Components

Via the `references` field, a component can obtain allocated ports from other components within the same role:

```yaml
- name: worker
  size: 2
  annotations:
    rolebasedgroup.workloads.x-k8s.io/port-allocator: |
      {
        "allocations": [
          {
            "name": "worker-grpc",
            "env": "WORKER_GRPC_PORT",
            "scope": "PodScoped"
          }
        ],
        "references": [
          {
            "env": "LEADER_GRPC_PORT",
            "from": "prefill.leader.leader-grpc"
          }
        ]
      }
```

#### Host Port Scheduling

For every allocation, the controller declares the allocated value as `containerPort` on the first container. For Pods with `hostNetwork: true`, it also sets `hostPort` to the same value so the default scheduler's NodePorts plugin can avoid placing multiple Pods with the same randomly allocated port on one node. Pods that do not use host networking keep `hostPort` unset; `containerPort` is declarative and does not reserve a node port.

#### references Parameter Reference
| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `env` | string | Yes | Environment variable name injected into containers |
| `from` | string | Yes | Reference format: `{roleName}.{componentName}.{portName}` |

A reference resolves within the current RoleInstance; the `{roleName}` segment is not used for the lookup, so cross-role references are not supported. The controller first looks for a PodScoped port of the first Pod of the target component (lookup key `<firstPodName>.<portName>`) and falls back to the component's RoleScoped port, so a reference to a RoleScoped port resolves to the value shared by the whole component.

The first Pod name depends on the role pattern:

| Role pattern | First Pod of the target component |
| --- | --- |
| `customComponentsPattern` | `<instanceName>-<componentName>-0` |
| `leaderWorkerPattern` | `<instanceName>-0` for `leader`, `<instanceName>-1` for `worker` |
| `standalonePattern` | `<instanceName>` |

A `standalonePattern` role has a single component named after the role, so the `{componentName}` segment of `from` (and the RoleScoped fallback key `<componentName>.<portName>`) must be the role name.


### Port Allocation Storage and Propagation

Port values propagate through annotations across resource levels, without relying on ConfigMaps or additional CRDs:

```plain
RoleInstanceSet (RoleScoped port allocation)
    │  Annotation: <component>.<portName> = "30001"
    │
    ▼
RoleInstance (PodScoped port allocation + RoleScoped copy)
    │  Annotation: <component>.<portName> = "30001"  (RoleScoped copy)
    │  Annotation: <podName>.<portName>   = "30002"  (PodScoped new allocation)
    │
    ▼
Pod (environment variable injection + Pod annotation injection)
    Env: LEADER_GRPC_PORT=30001
    Env: WORKER_GRPC_PORT=30002
    Pod annotation: (if annotationKey is configured)
```

---

## Component Discovery

For scenarios in `CustomComponentsPattern` where discovering other components' **addresses and ports** is needed, RBG provides the `component-discovery` annotation. Unlike port allocation's `references`, component discovery can obtain both the target component's FQDN address and dynamically allocated port simultaneously.

### Configuring Component Discovery

Component discovery is configured via the annotation `rolebasedgroup.workloads.x-k8s.io/component-discovery`:

```yaml
- name: router
  size: 1
  annotations:
    rolebasedgroup.workloads.x-k8s.io/component-discovery: |
      {
        "addressRefs": [
          {
            "env": "LEADER_ADDR",
            "component": "leader",
            "index": 0
          },
          {
            "env": "WORKER_0_ADDR",
            "component": "worker",
            "index": 0
          }
        ],
        "portRefs": [
          {
            "env": "LEADER_GRPC_PORT",
            "component": "leader",
            "portName": "leader-grpc"
          },
          {
            "env": "WORKER_0_GRPC_PORT",
            "component": "worker",
            "portName": "worker-grpc",
            "index": 0
          }
        ]
      }
```

#### addressRefs Parameter Reference
| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `env` | string | Yes | Environment variable name injected into containers |
| `component` | string | Yes | Target component name |
| `index` | int | No | Pod index within the target component (default 0) |


Injected value is the full FQDN: `{podName}.{svcName}.{namespace}.svc.cluster.local`

#### portRefs Parameter Reference
| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `env` | string | Yes | Environment variable name injected into containers |
| `component` | string | Yes | Target component name |
| `portName` | string | Yes | Logical port name (corresponds to the `name` field in port allocation) |
| `index` | int | No | Pod index within the target component (only needed for PodScoped ports) |


Port resolution first looks up the PodScoped value (`<podName>.<portName>`), then falls back to the RoleScoped value (`<componentName>.<portName>`).

---

## Complete Example: Three-Component Inference Service

The following example demonstrates an inference service with leader, worker, and router components, combining port allocation and component discovery:

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: pd-server
spec:
  roles:
    - name: prefill
      replicas: 1
      customComponentsPattern:
        components:

          # ── leader: 1 Pod, allocates RoleScoped port ──
          - name: leader
            size: 1
            annotations:
              rolebasedgroup.workloads.x-k8s.io/component-depends-on: |
                {"deleteAfter": ["router"]}
              rolebasedgroup.workloads.x-k8s.io/port-allocator: |
                {
                  "allocations": [
                    {
                      "name": "leader-grpc",
                      "env": "LEADER_GRPC_PORT",
                      "scope": "RoleScoped"
                    }
                  ]
                }
            template:
              spec:
                hostNetwork: true
                containers:
                  - name: leader
                    image: inference-engine:v1.0
                    command: ["./start-leader", "--port", "$(LEADER_GRPC_PORT)"]

          # ── worker: 2 Pods, allocates PodScoped ports + discovers leader ──
          - name: worker
            size: 2
            annotations:
              rolebasedgroup.workloads.x-k8s.io/component-depends-on: |
                {"deleteAfter": ["router"]}
              rolebasedgroup.workloads.x-k8s.io/port-allocator: |
                {
                  "allocations": [
                    {
                      "name": "worker-grpc",
                      "env": "WORKER_GRPC_PORT",
                      "scope": "PodScoped"
                    }
                  ]
                }
              rolebasedgroup.workloads.x-k8s.io/component-discovery: |
                {
                  "portRefs": [
                    {
                      "env": "LEADER_GRPC_PORT",
                      "component": "leader",
                      "portName": "leader-grpc"
                    }
                  ],
                  "addressRefs": [
                    {
                      "env": "LEADER_ADDR",
                      "component": "leader",
                      "index": 0
                    }
                  ]
                }
            template:
              spec:
                hostNetwork: true
                containers:
                  - name: worker
                    image: inference-engine:v1.0
                    command:
                      - "./start-worker"
                      - "--port"
                      - "$(WORKER_GRPC_PORT)"
                      - "--leader"
                      - "$(LEADER_ADDR):$(LEADER_GRPC_PORT)"

          # ── router: 1 Pod, discovers leader and all workers ──
          - name: router
            size: 1
            annotations:
              rolebasedgroup.workloads.x-k8s.io/component-depends-on: |
                {"startAfter": ["leader", "worker"]}
              rolebasedgroup.workloads.x-k8s.io/component-discovery: |
                {
                  "portRefs": [
                    {
                      "env": "LEADER_GRPC_PORT",
                      "component": "leader",
                      "portName": "leader-grpc"
                    },
                    {
                      "env": "WORKER_0_GRPC_PORT",
                      "component": "worker",
                      "portName": "worker-grpc",
                      "index": 0
                    },
                    {
                      "env": "WORKER_1_GRPC_PORT",
                      "component": "worker",
                      "portName": "worker-grpc",
                      "index": 1
                    }
                  ],
                  "addressRefs": [
                    {
                      "env": "LEADER_ADDR",
                      "component": "leader",
                      "index": 0
                    },
                    {
                      "env": "WORKER_0_ADDR",
                      "component": "worker",
                      "index": 0
                    },
                    {
                      "env": "WORKER_1_ADDR",
                      "component": "worker",
                      "index": 1
                    }
                  ]
                }
            template:
              spec:
                hostNetwork: true
                containers:
                  - name: router
                    image: inference-engine:v1.0
                    command:
                      - "./start-router"
                      - "--leader"
                      - "$(LEADER_ADDR):$(LEADER_GRPC_PORT)"
                      - "--workers"
                      - "$(WORKER_0_ADDR):$(WORKER_0_GRPC_PORT),$(WORKER_1_ADDR):$(WORKER_1_GRPC_PORT)"
```

### Injected Environment Variables

After deployment, the environment variables actually injected into each component's Pods:

**leader Pod:**

| Environment Variable | Example Value | Description |
| --- | --- | --- |
| `LEADER_GRPC_PORT` | `30142` | RoleScoped port allocated by the port allocator |
| `RBG_GROUP_NAME` | `pd-server` | RBG name |
| `RBG_ROLE_NAME` | `prefill` | Role name |


**worker-0 Pod:**

| Environment Variable | Example Value | Description |
| --- | --- | --- |
| `WORKER_GRPC_PORT` | `31205` | PodScoped port (different for each worker) |
| `LEADER_GRPC_PORT` | `30142` | Referenced from leader's RoleScoped port |
| `LEADER_ADDR` | `pd-server-prefill-0-...s-pd-server-prefill.default.svc.cluster.local` | Leader's FQDN address |


**worker-1 Pod:**

| Environment Variable | Example Value | Description |
| --- | --- | --- |
| `WORKER_GRPC_PORT` | `32718` | PodScoped port different from worker-0 |
| `LEADER_GRPC_PORT` | `30142` | Same as worker-0 (RoleScoped) |
| `LEADER_ADDR` | `pd-server-prefill-0-...s-pd-server-prefill.default.svc.cluster.local` | Same as worker-0 |


**router Pod:**

| Environment Variable | Example Value | Description |
| --- | --- | --- |
| `LEADER_GRPC_PORT` | `30142` | Referenced from leader |
| `LEADER_ADDR` | `pd-server-prefill-0-...` | Leader address |
| `WORKER_0_GRPC_PORT` | `31205` | worker-0's port (specified via index: 0) |
| `WORKER_0_ADDR` | `pd-server-prefill-0-...` | worker-0's address |
| `WORKER_1_GRPC_PORT` | `32718` | worker-1's port (specified via index: 1) |
| `WORKER_1_ADDR` | `pd-server-prefill-0-...` | worker-1's address |


---

## Scenario Selection Guide
| Scenario | Recommended Approach | Description |
| --- | --- | --- |
| **Co-located deployment, fixed ports** | Headless Service + DNS + ConfigMap | All Pods use the same port; obtain addresses via DNS or ConfigMap |
| **PD disaggregation, fixed ports** | Headless Service + DNS + ConfigMap | Prefill and Decode each use fixed ports; ConfigMap automatically maintains full cluster topology |
| **hostNetwork + RDMA** | Port Allocation + Component Discovery | Multiple Pods on the same node need different ports; dynamically allocated via port allocator |
| **CustomComponentsPattern multi-component communication** | Port Allocation + Component Discovery + Dependency Management | Components need to discover each other's addresses and dynamic ports |


---

## Verification

```bash
# View automatically created Headless Services
kubectl get svc -l rbg.workloads.x-k8s.io/group-name=<rbg-name>

# Verify DNS resolution (from any Pod in the cluster)
kubectl exec -it <any-pod> -- nslookup <rbg-name>-<role-name>-0.s-<rbg-name>-<role-name>.<namespace>.svc.cluster.local

# View the automatically created ConfigMap
kubectl get configmap <rbg-name> -o yaml

# View the ConfigMap content mounted in a Pod
kubectl exec -it <pod-name> -- cat /etc/rbg/config.yaml

# View environment variables injected into a Pod
kubectl exec -it <pod-name> -- env | grep RBG_

# View port allocation results (PodScoped scenario)
kubectl exec -it <pod-name> -- env | grep -E 'LEADER_GRPC_PORT|WORKER_GRPC_PORT'

# View port values in RoleInstance annotations
kubectl get roleinstance <name> -o jsonpath='{.metadata.annotations}'
```

## Related Documents

+ [Deploying Inference Services with RBG](./01-deploy-inference-service.md)
+ [Configuring Rolling Update Strategies](./03-configuring-rolling-updates.md)
+ In-Place Update and In-Place Scheduling
