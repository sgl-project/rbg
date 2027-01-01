# KEP-541: Runtime Prefill/Decode Role Switching for PD-Disaggregated Inference

English | [简体中文](README.zh-CN.md)

<!-- toc -->

- [Release Signoff Checklist](#release-signoff-checklist)
- [Summary](#summary)
- [Motivation](#motivation)
    - [Goals](#goals)
    - [Non-Goals](#non-goals)
- [Proposal](#proposal)
    - [User Stories](#user-stories)
    - [Notes/Constraints/Caveats](#notesconstraintscaveats)
    - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
    - [The Contract](#the-contract)
    - [Declaring the Runtime Key](#declaring-the-runtime-key)
    - [Why Externally Written Values Survive](#why-externally-written-values-survive)
    - [Switch Flow](#switch-flow)
        - [How Router Membership Changes](#how-router-membership-changes)
    - [Switcher Placement](#switcher-placement)
    - [Test Plan](#test-plan)
        - [Prerequisite testing updates](#prerequisite-testing-updates)
        - [Unit tests](#unit-tests)
        - [Integration tests](#integration-tests)
        - [e2e tests](#e2e-tests)
    - [Graduation Criteria](#graduation-criteria)
        - [Alpha](#alpha)
        - [Beta](#beta)
        - [GA](#ga)
        - [Deprecation](#deprecation)
    - [Upgrade / Downgrade Strategy](#upgrade--downgrade-strategy)
    - [Version Skew Strategy](#version-skew-strategy)
- [Production Readiness Review Questionnaire](#production-readiness-review-questionnaire)
    - [Feature Enablement and Rollback](#feature-enablement-and-rollback)
    - [Rollout, Upgrade and Rollback Planning](#rollout-upgrade-and-rollback-planning)
    - [Monitoring Requirements](#monitoring-requirements)
    - [Dependencies](#dependencies)
    - [Scalability](#scalability)
    - [Troubleshooting](#troubleshooting)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
    - [Request Delivery and RI Write-Back](#request-delivery-and-ri-write-back)
    - [First Supported Router and Integration Protocol](#first-supported-router-and-integration-protocol)
    - [Dedicated readinessGate Managed by the RI Controller](#dedicated-readinessgate-managed-by-the-ri-controller)
    - [Including the Annotation Fix in the First Slice](#including-the-annotation-fix-in-the-first-slice)
    - [Switcher Placement and Cross-Repository Responsibilities](#switcher-placement-and-cross-repository-responsibilities)
    - [Label Key and Enablement](#label-key-and-enablement)
    - [First Validation Deployment and Future Support Boundaries](#first-validation-deployment-and-future-support-boundaries)
- [Infrastructure Needed](#infrastructure-needed)

<!-- /toc -->

## Release Signoff Checklist

Items marked with (R) are required *prior to targeting this enhancement to a milestone or release*.

- [ ] (R) The enhancement issue is in the release milestone and links to the KEP directory (excluding the original PR that introduced the KEP)
- [ ] (R) KEP approvers have approved setting the KEP status to `implementable`
- [ ] (R) Design details are sufficiently documented
- [ ] (R) A test plan is in place
- [ ] (R) Graduation criteria are in place
- [ ] (R) Production readiness review is complete
- [ ] (R) Production readiness review is approved
- [ ] The Implementation History section is up to date for the current milestone
- [ ] User-facing documentation has been written
- [ ] Supporting materials are in place, including additional design documents, discussion links, relevant PRs or issues, and release notes

## Summary

SGLang `v0.5.23` allows an engine with a loaded model to switch between Prefill and Decode in supported configurations. RBG continues to use `rbg.workloads.x-k8s.io/role-name` to manage topology identity. A Pod in `pdmix-pool` can change its serving role while keeping its UID and workload membership. [SGLang v0.5.23][sglang-release] · [Original request in #541][issue-541]

This KEP, proposed in #596, describes a phased end-to-end design for role switching across RBG and the inference runtime. The first slice uses the existing RBG API and CRDs. It proposes fixing an in-place update bug that clears the entire annotation map when the last template annotation is removed, adding metadata regression tests, and providing a GPU-free v1alpha2 example. The first slice uses the existing native RoleInstance path and can be validated independently within RBG. [Joint design suggestion from diw-zw][review-co-design] · [Proposal author's public response][scope-reply]

The first candidate for joint integration is SGLang Router with EndpointSlice discovery. A higher-level component initiates the switch through a request annotation on the RoleInstance (RI). Patio initiates draining through its container `readinessProbe`, confirms that dispatch has stopped and the engine has drained, and then switches the engine. The RI controller publishes the new role based on the verified engine result. Patio resumes traffic after confirming that the old endpoints have been removed. Completion is confirmed from membership in the target pool and request records at each entry point that dispatches traffic. [Switch flow](#switch-flow) · [First supported router and integration protocol](#first-supported-router-and-integration-protocol)

## Motivation

The prefill-to-decode capacity ratio a workload needs changes with its request mix. Long prompts with short answers require more prefill capacity. Short prompts with long generations require more decode capacity. Currently, changing the ratio requires tearing down engine instances and relaunching them with a different `--disaggregation-mode`. This reloads weights, reallocates the KV pool, and incurs a full cold start.

SGLang eliminates this overhead. The token KV pool is role-independent, and Prefill and Decode allocate the same KV memory structures. Switching tears down and rebuilds only a small set of role-specific disaggregation structures, then resumes the scheduler event loop for the new role. Upstream reports that weights, KV cache, CUDA Graphs, free GPU memory, and thread counts remained stable over 100 consecutive role switches.

The contract relies on two parts of the RBG prerelease `v0.9.0-alpha.5` implementation. [RBG v0.9.0-alpha.5][rbg-release]

1. When a RoleInstance creates a Pod, it gets labels and annotations from the component template. Steady-state reconciliation skips reapplying template metadata to existing Pods. [Pod creation][instance-core]
2. An in-place update generates its metadata patch by comparing the **template metadata in the old and new ControllerRevisions**, then applies the patch to a freshly read Pod. [`inplace_update_defaults.go`][pod-inplace-defaults]

The original issue asks for tests and documentation to establish these two behaviors. The existing envtest prototype covers some paths. Reproducing the removal of the final template annotation also shows that revision-based diffing alone is insufficient to preserve other annotations.

### Goals

1. Describe an end-to-end switch with `sgl-router` EndpointSlice discovery, from the initial request to actual dispatch in the target pool. Define the responsibilities of the RI, Pod, Patio, engine, and router, along with observable safety conditions.
2. Use regression tests on the native RoleInstance path to establish the metadata contract for externally managed keys, and propose per-key deletion of annotations explicitly removed from the template.
3. Provide a reproducible GPU-free v1alpha2 example that demonstrates initial values from the Standalone template, external key ownership on a Pod with the same UID, and the result after Pod replacement.

### Non-Goals

1. The first slice uses the existing RBG API and CRDs. Enablement, the probe that controls traffic admission, and write-back permissions will be evaluated as part of the joint integration design.
2. A higher-level component decides when to switch and which instance to select. Request draining, KV transfer, and the engine switch remain the responsibility of the runtime and engine.
3. Workload lifecycle, scheduling, and topology identity retain their existing semantics. First-slice validation uses local RBG regression tests and the documentation example. Live engine and router integration is deferred to a later phase.

## Proposal

The proposal uses the four-role topology from #541. The fixed roles continue to provide baseline capacity. Runtime switching changes only the serving identity of the target instance in `pdmix-pool`.

| Role | Meaning |
| --- | --- |
| `prefill` | Workload dedicated to prefill |
| `decode` | Workload dedicated to decode |
| `router` | Router and traffic entry point |
| `pdmix-pool` | Pool of engines that can switch roles |

The first slice verifies the RBG metadata contract. The joint design starts with a request annotation on the RI. Readiness controls whether the Pod can receive traffic, and the Pod's serving-role label determines which P/D Service selects it. Actual dispatch by `sgl-router` confirms completion. [Metadata contract](#the-contract) · [Test plan](#test-plan) · [Switch flow](#switch-flow) · [Component responsibilities](#switcher-placement)

### User Stories

#### Story 1

As an inference platform operator, I want to adjust the P:D ratio of a running deployment without cold-starting engines. That way, I can avoid reloading weights and a temporary drop in capacity when the distribution of prompt and generation lengths changes.

#### Story 2

As a runtime developer, I want to know how to obtain the requested target role, when I can publish the serving role, and how to resume the same operation after an interruption.

#### Story 3

As an RBG maintainer, I want tests to fail if someone introduces drift correction for existing Pods, because a seemingly reasonable change could silently break every deployment that relies on runtime role switching.

### Notes/Constraints/Caveats

#### Scope of `spec.roles[].labels` Propagation

RBG currently writes `spec.roles[].labels` to the RoleInstanceSet. The default Stateful path copies these labels when it creates an RI. Pod creation uses component-template metadata and instance identity keys. There is currently no contract for continuously projecting label changes from an existing RI to existing Pods. The first-slice example sets the initial value in the Pod template. Serving-role propagation in the joint design requires new controller behavior. [RoleInstanceSet labels][ris-labels] · [New RI creation][ri-labels] · [Pod creation][instance-core]

#### Serving Readiness and Serving Role

Patio's readiness probe indicates whether the instance can receive new requests. Kubernetes supports using a separate readiness probe for a container to take itself out of service during maintenance. The serving-role label determines which P/D Service selects the Pod. The old label stays in place during draining. Once the probe makes the Pod unready, verify that the old pool has actually stopped dispatching to it. Before resuming traffic, verify engine health and the live role, publish the new label, and confirm that the old Service's EndpointSlices have removed the Pod UID. [Kubernetes guidance on taking a container out of service][k8s-readiness-maintenance] · [Switch flow](#switch-flow) · [EndpointSlice readiness][k8s-slice-ready]

#### Patio Injection and Workload Updates

`spec.roles[].engineRuntimes[].profileName` references a `ClusterEngineRuntimeProfile` to inject the Patio container and a Downward API volume during deployment. `ClusterEngineRuntimeProfile.spec.updateStrategy` is deprecated. The controller has never used it to trigger a rolling update. To change a referenced profile, publish a new one and migrate references according to the workload's update strategy. For a new Pod that participates in switching, Patio returns `503` from `/ready` until it verifies the instance identity, engine state, and serving role. [Runtime profile and update constraints][profile-doc] · [v1alpha2 injection example][engine-runtime-example]

#### Scale-down Does Not Account for a Pod's Serving Role

On the default Stateful path, reducing a role's replica count causes the RoleInstanceSet to delete entire RoleInstances with the highest ordinals first. [`newComponentPodGroup`][instance-core] handles component Pods within a single RoleInstance. Neither path adjusts the scale-down order based on the serving role. [Instance scale-down logic][stateful-scale]

For example, scaling `pdmix-pool` down from 8 consecutively numbered instances to 6 removes instances 6 and 7 first. If those happen to be the last two Prefill instances, the remaining pool loses its Prefill capacity. Before scaling down, operators or the external control plane should check the actual serving roles of the instances to be deleted, the remaining capacity, and any traffic that must first be withdrawn.

#### System Labels That Affect Pod Lifetime

RBG owns `controller-revision-hash`. If the controller cannot find a matching ControllerRevision after the label changes, it may recreate the Pod. The native RI path uses `rbg.workloads.x-k8s.io/component-id` to identify components. An unparseable value sends the Pod down the deletion path. The metadata contract in the first slice is scoped by actual key ownership. [Key ownership review][review-keys] · [Component identity parsing][instance-utils] · [Instance reconciliation][instance-scale]

#### Upstream Backend and Parallelism Constraints

Joint validation is limited to homogeneous P/D configurations. The Pod UID, running engine process, TP, DP, EP, and model topology stay the same throughout the switch. Use an SGLang build that exposes the runtime switching API and enable it with `--enable-pd-role-switch`. The KV transfer backend must advertise `supports_role_switch` and implement the cleanup hook. The upstream end-to-end results used MoRI, a TP 8 MoE configuration, and AMD MI355X and MI300X GPUs. EP, DP attention, all-to-all, and other backend or hardware combinations must be verified for the intended deployment. MoRI allocates its all-to-all dispatch buffers according to the startup role. [Upstream SGLang validation][sglang-pr]

### Risks and Mitigations

| Risk | Mitigation |
| --- | --- |
| In-place updates overwrite externally managed keys | Cover immediate writes, writes after the grace period, and revision-only updates with regression tests. When removing the last template annotation, verify per-key removal and confirm that the update completes. |
| New propagation behavior affects existing workloads | Project only the agreed switch request, serving-role key, and operation ID for participating instances. Verify that nonparticipating objects retain the same templates, revisions, and Pod UIDs across upgrades. |
| An entry point still dispatches new requests, or requests and KV transfers remain in flight | Confirm independently that the entry point has stopped dispatching and the engine has drained before calling the engine. |
| An old operation, process restart, or Pod replacement publishes a stale role | Bind the operation ID, RI UID, Pod UID, and process identity. On recovery, read the current role, health, and routing membership again. |
| EndpointSlices or router instances converge at different times | Confirm that dispatch has stopped at every entry point that serves traffic. Before restoring readiness, verify the new label and all EndpointSlices for the old Service. After restoring readiness, verify that the same UID receives traffic only in the target pool. |
| Scale-down removes the last instance serving a role | Check the actual serving roles of the Stateful scale-down targets and the capacity remaining in the pool. |

## Design Details

### The Contract

**Externally managed keys in the first slice.** This contract covers custom labels and annotations owned by users or external components that RBG does not manage on the native RoleInstance path. RBG updates `controller-revision-hash` and its system keys under `rbg.workloads.x-k8s.io/`. [Key ownership review][review-keys]

| Event | Guaranteed behavior |
| --- | --- |
| Pod creation, or recreation of a Pod with the same name and a new UID | Initialize the Pod from the template in effect at creation. External values that existed only on the old Pod do not carry over. |
| Reconciliation or a supported in-place update for the same UID, with the corresponding template key unchanged | Preserve the external value on the existing Pod. This also applies when neither template version declares the key. |
| The new template explicitly adds, changes, or deletes a key | Apply the template change to that key and preserve other unchanged external keys. |

**Serving roles in later phases.** For participating instances, the RI controller is the sole writer of the agreed Pod serving-role key. It propagates the current operation and the serving role approved for publication to the existing Pod with the matching UID. Propagation updates only the agreed Pod metadata and preserves component templates, revisions, topology identity, and other independently managed keys. A new Pod gets a new UID, which invalidates operations targeting the previous UID. RBG continues to manage topology and lifecycle. Patio executes the switch, and the router maintains membership through EndpointSlice discovery. [Joint design review][review-co-design] · [Request delivery and RI write-back options](#request-delivery-and-ri-write-back)

### Declaring the Runtime Key

This GPU-free Standalone example verifies the first-slice contract for externally managed keys. Set the initial label under `metadata.labels` in the Pod template. The example key is for demonstration. The key and enablement mechanism for the joint design remain under review. [Label Key and Enablement](#label-key-and-enablement)

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: sglang-pd
spec:
  roles:
    - name: pdmix-pool
      replicas: 1
      standalonePattern:
        template:
          metadata:
            labels:
              # Workload identity used by the Service selector.
              app: sglang-pd
              # Example user-managed label for the first slice.
              inference.workload.x-k8s.io/pd-role: decode
          spec:
            containers:
              - name: example
                image: registry.k8s.io/pause:3.10
```

```yaml
apiVersion: v1
kind: Service
metadata:
  name: pd-prefill
spec:
  selector:
    app: sglang-pd
    inference.workload.x-k8s.io/pd-role: prefill
  ports:
    - port: 8000
      targetPort: 8000
```

Create both objects in the same test namespace and run the following commands there. To get a Pod UID, run `kubectl get pod <pod-name> -o jsonpath='{.metadata.uid}'`. To list the Pod UIDs in the Prefill Service's EndpointSlices, run `kubectl get endpointslices -l kubernetes.io/service-name=pd-prefill -o go-template='{{range .items}}{{range .endpoints}}{{with .targetRef}}{{with .uid}}{{println .}}{{end}}{{end}}{{end}}{{end}}'`.

1. **Initial template value.** Once the pool Pod is ready, record its name and UID. Confirm that `pd-role=decode` and that the `pd-prefill` EndpointSlices do not contain the UID.
2. **Label on an existing Pod.** Run `kubectl label pod <pod-name> inference.workload.x-k8s.io/pd-role=prefill --overwrite`. After reconciliation and discovery converge, confirm that the label is `prefill`, the Pod retains its UID, and the `pd-prefill` EndpointSlices contain that UID.
3. **Recreation.** Delete the test Pod and wait for RBG to recreate it. Verify that the replacement has a different UID and initializes the label to `decode` from the template. Once the replacement Pod is ready and the EndpointSlices converge, confirm that the `pd-prefill` EndpointSlices contain neither the old UID nor the new UID.

This example verifies label preservation, initialization after Pod recreation, and Service selector matching. The Pod runs the `pause` container.

Deployments that use fixed addresses or route through a Service VIP must separately verify the actual traffic path and PD bootstrap pairing. [Fixed-address example][pd-standalone] · [Service discovery review][review-discovery]

### Why Externally Written Values Survive

When the RI creates a Pod, it takes initial values from the component template. An in-place update generates a metadata patch from the template differences between the **old and new ControllerRevision** objects and applies it to a freshly read Pod. Immediate updates, the second write after the grace period, and `onlyUpdateRevision` all retry on concurrent conflicts. The regression test changes both the image and an explicit template key. It verifies that both changes take effect, exercising the Pod metadata write path. [Pod creation][instance-core] · [Patch generation][pod-inplace-defaults] · [Write path review][review-cheyang]

**Annotation defect proposed for the first slice.** A local envtest reproduction during development changed the image and removed the last template annotation. This produced `{"metadata":{"annotations":null}}` and cleared both external annotations and the in-place update state. The proposed patch lists only the keys removed from the old template, for example `{"metadata":{"annotations":{"example.com/template":null}}}`. RBG `v0.9.0-alpha.5` still uses the same patch generation path. The per-key merge semantics have been checked. Reproduction in envtest on the release version and regression testing of the fix are pending. Deferred patches saved before an upgrade still execute as recorded. [Patch generation][pod-inplace-defaults] · [Write after the grace period][pod-inplace]

### Switch Flow

This example uses a single-Pod Standalone RI in `pdmix-pool`. The target Pod initially serves Prefill, and both role pools have other available members. For initial joint validation, use `sgl-router` EndpointSlice discovery and track the same Pod UID, the same engine process, and the operation ID throughout. Prefill and Decode use the same configuration, and TP, DP, EP, and model topology stay the same throughout the switch. The example uses Patio's HTTP `readinessProbe`, with Patio writing back to its RI under restricted permissions. The annotations, label, and result phases are examples. The final interfaces are subject to review. [Joint design review][review-co-design] · [Request delivery and RI write-back options](#request-delivery-and-ri-write-back)

```mermaid
sequenceDiagram
    participant Requester as Upstream requester
    participant RI as RoleInstance
    participant RBG as RI controller
    participant Patio
    participant Pod as Target Pod and kubelet
    participant Discovery as Service and EndpointSlice
    participant Router as sgl-router
    participant Engine as SGLang

    Requester->>RI: Submit target Decode, operation ID, and target identity
    RI-->>RBG: The controller reads the request
    RBG->>Pod: Verify identity and project the request annotation
    Pod-->>Patio: The Downward API volume exposes the request
    Note over Patio,Engine: Bind the operation to the current engine process and verify its live role is Prefill
    Patio->>Patio: Disable traffic admission in the Patio process
    Pod->>Patio: kubelet probes GET /ready
    Patio-->>Pod: HTTP 503
    Pod-->>Discovery: Pod Ready=False with the prefill label in place
    Discovery-->>Router: The old pool loses the ready endpoint for this UID
    Patio->>Discovery: Check that no EndpointSlice for the old Service has a ready endpoint for this UID
    Patio->>Router: Check every entry point that routes traffic
    Router-->>Patio: The old pool stops sending new requests to the target
    Note over Patio,Engine: Independently confirm that in-flight requests, queues, and KV transfers have drained
    Patio->>Engine: POST /pd_role_switch with Decode as the target
    Patio->>Engine: Check engine health and GET /model_info
    Engine-->>Patio: The same engine process is healthy and its live role is Decode
    Patio->>RI: Conditionally write EngineVerified and record the live role decode
    RI-->>RBG: The controller reads the result for publication
    RBG->>Pod: Project the decode label to the Pod with the same UID
    Note over Patio: /ready continues to return 503
    Pod-->>Patio: The Downward API role file shows decode
    Patio->>Discovery: Verify that every EndpointSlice for the old Service has removed this UID
    Patio->>Router: Verify that all old entry points still withhold traffic
    Patio->>Engine: Recheck the health and live role of the same process
    Patio->>Patio: Re-enable traffic admission in the Patio process
    Pod->>Patio: kubelet probes GET /ready
    Patio-->>Pod: HTTP 200
    Pod-->>Discovery: Pod Ready=True
    Discovery-->>Router: The target Service publishes a ready endpoint
    Patio->>Router: Verify that the same UID receives traffic only from the target pool
    Patio->>RI: Conditionally write Completed after confirming the target Pod handled a Decode request
```

1. **Submit and project the request.** The authorized upstream requester uses `PATCH` on the target `RoleInstance.metadata.annotations["inference.workload.x-k8s.io/role-switch-request"]` to set `operationId`, `targetRole: decode`, `riUID`, and `podUID`. Updating the instance annotation preserves the template inputs to the revision. Retries reuse the same operation ID, and the server rejects attempts to replace an active operation. The RI controller verifies both UIDs and Pod ownership, then writes the request under the same key in the target `Pod.metadata.annotations`. The Downward API projects it to `/var/run/rbg/switch/request`. Patio rereads the projected data, verifies the current RI request and its own Pod UID, binds the operation to the current engine process, and confirms via `GET /model_info` that its live role is Prefill. [RI watch][ri-watch] · [Revision inputs][ri-revision] · [Downward API volume][downward-volume]
2. **Stop routing and drain through Patio's readiness probe.** At Pod creation, configure `readinessProbe.httpGet` on the Patio container with `path: /ready` and `port: 9091`. During the switch, Patio sets its process-local traffic admission flag, for example `acceptingTraffic`, to `false`. This makes `/ready` return `503` while the `prefill` label stays in place. The kubelet sets the Patio container's `ready` status to `false` and updates the Pod's `ContainersReady` and `Ready` conditions accordingly. Both P/D Services set `spec.publishNotReadyAddresses=false`. With read-only access or through a trusted observer, Patio checks every EndpointSlice for the old Service for `endpoints[].targetRef.uid` and confirms that the UID is absent or that the matching endpoint has `conditions.ready=false`. Patio then verifies that every router serving traffic has stopped sending new requests to that UID. After routing stops, independently verify that in-flight requests, pending queues, and KV transfers have drained. [Kubernetes probes][k8s-readiness-probe] · [EndpointSlice readiness conditions][k8s-slice-ready] · [Drain review][review-drain]
3. **Switch and verify the engine.** Start SGLang with `--enable-pd-role-switch`. Patio contacts the engine's management address from within the same Pod and calls `POST /pd_role_switch` with `new_role: decode` in the JSON request. Include `decode_cuda_graph_memory_gb` when capturing the Decode CUDA graph for the first time. Record `success` and `safe_to_restore` from the response. Keep the instance out of rotation while the engine is busy. If the call times out, check the current process and its live role before deciding whether to retry. Independently verify that `GET /health_generate` returns `200` and `GET /model_info` reports `disaggregation_mode: decode` for the same process. Patio's `/ready` continues to return `503` throughout this step. [v0.5.23 HTTP switch endpoint][engine-switch-http] · [Engine switch][engine-switch] · [Engine health][engine-health] · [Live role][engine-live]
4. **Publish the new role and let Patio restore readiness.** Patio conditionally updates its own `RoleInstance.metadata.annotations["inference.workload.x-k8s.io/role-switch-result"]` with `observedRole: decode` and `phase: EngineVerified`, associating the result with the current operation, RI, Pod, and engine process. The RI controller validates the result and is the sole writer of `metadata.labels["inference.workload.x-k8s.io/pd-role"]` on the Pod with the same UID, setting it to `decode`. Patio reads the new label from `/var/run/rbg/switch/role`, confirms that every EndpointSlice for the old Service has removed the UID and that the old entry points are still withholding traffic, then rechecks the current operation and the health and live role of the same process. Once these conditions hold, Patio sets the process-local traffic admission flag to `true`, making `/ready` return `200`. Use `metadata.resourceVersion` or an equivalent precondition to protect the RI result write from concurrent updates. On conflict, reread and verify the current phase. [RI write-back options](#request-delivery-and-ri-write-back)
5. **Verify actual routing in the target pool and record completion.** After `/ready` returns `200` again, wait for the kubelet to report `Pod Ready=True` and for the target EndpointSlice to publish a `ready=true` endpoint for the same UID. Use the membership and request records at every router serving traffic to confirm that the same `{namespace}/{podUID}` is eligible for traffic only in the Decode pool. Send a validation request and correlate its request ID with router dispatch records and engine logs from the same Pod to verify that it handled Decode. Then conditionally update `phase` to `Completed` in the existing RI result annotation. For the reverse switch, use a new `operationId` and verify that the old Decode pool stops routing to the Pod, the effective Prefill bootstrap port is correct, and the same Pod handles Prefill traffic and completes KV transfers.

**Recovery.** `/ready` defaults to `503` when Patio starts or restarts. Use the persisted RI request and result and the projected role label to recheck the current operation, Pod UID, engine process, health, live role, and old entry points. If the same process is healthy in the target role, resume at result write-back or publication and recheck the conditions in step 4 before restoring readiness. A change in the engine process or Pod UID invalidates the prior result. Keep the instance out of rotation if its state is unclear, the engine is unhealthy, or a required entry point cannot be verified. To restore the previous role, first verify that the engine permits restoration and that the previous role is healthy. Then confirm that the corresponding label has taken effect and the endpoints for the other role have been withdrawn. After restoring readiness, verify actual routing as in step 5. Return `503` again if the observed role pool is inconsistent. [Engine rejection and recovery semantics][review-cheyang]

#### How Router Membership Changes

The two P/D Services select members by their Pod serving-role labels and set `publishNotReadyAddresses=false`. RBG's automatically generated headless Service for topology sets this field to `true`. This discovery path uses separate P/D Services. The router's `--prefill-selector` and `--decode-selector` match labels on EndpointSlice objects. The deployment must ensure that the Service and EndpointSlice labels satisfy the corresponding router selectors. Ownership of the P/D Services remains to be confirmed. [RBG topology Service][rbg-topology-service] · [Deployment guide][sgl-rbg-guide] · [EndpointSlice classification][sgl-slice-classify] · [EndpointSlice readiness conditions][k8s-slice-ready]

Under the SGLang `v0.5.23` tag, the `sgl-router` source skips endpoints with `ready=false` and merges membership across EndpointSlices by Pod UID. To verify withdrawal, check all relevant slices and the routers that serve traffic to confirm that old membership has been withdrawn and new dispatches have stopped. After the old slices remove the UID, Pod readiness returns, and the new member is discovered, check the actual role pool. Member re-entry or a missing Prefill bootstrap port can trigger a new probe, and the startup role from `/server_info` can override the discovery result. [Readiness filtering][sgl-slice-ready] · [Membership aggregation][sgl-slice-union] · [Reprobes][sgl-router-discovery] · [Port retry][sgl-port-retry]

<<[UNRESOLVED First-release routing support]>>

[Reproduction in SGLang #53570][router-live-role-issue] · [SGLang PR #54097][router-live-role-fix]

Before the KEP moves to `implementable`, complete the Kubernetes retests below, identify the first supported router release and artifact, and specify the upstream fix or a verifiable alternative for determining the live role and the effective Prefill port. Validate actual traffic in both directions on the target deployment separately. [End-to-end tests](#e2e-tests) · [First Supported Router and Integration Protocol](#first-supported-router-and-integration-protocol) · [Routing review][review-cheyang]

<<[/UNRESOLVED]>>

### Switcher Placement

| Component | Responsibility in the joint design |
| --- | --- |
| Upstream requester | Specifies the target instance, target role, and operation ID. Writes the RI request annotation with authorization. |
| RBG RI controller | Manages topology and lifecycle and projects the request and the role approved for publication to the Pod with the matching UID. It is the sole writer of the agreed Pod serving-role key. |
| Patio | Reads and verifies the current request through the Downward API. Stops and restores routing through its readiness probe. Confirms routing has stopped and the instance has drained, calls and verifies the engine switch, writes back or reports the result for the operation, and handles retries and recovery. |
| kubelet | Runs the Patio container readiness probe and updates the container readiness status and Pod `Ready` accordingly. |
| SGLang and router | SGLang performs the switch and reports the live role and health. The router maintains membership through EndpointSlice discovery, and each entry point serving traffic provides evidence of withdrawal and pool admission. |

Configure the Patio probes only for Pods that explicitly enable switching. When injecting Patio through a `ClusterEngineRuntimeProfile`, configure `readinessProbe` and `livenessProbe` in the Patio container definition under `spec.containers`. The joint design proposes adding a `/ready` endpoint to Patio to control traffic admission. `/health` serves as the liveness endpoint, and the engine management endpoint must remain reachable during withdrawal. Patio's control loop verifies state and updates the process-local traffic admission flag. The probe only reads that flag. A new Pod begins receiving traffic once its initial label matches the live role of a healthy engine and all active operations have been handled. Patio needs no write access to `pods/status`. RBG `v0.9.0-alpha.5` uses `ContainersReady` to determine instance runtime readiness under its default policy, which can affect other Pods in the same RI. The example therefore covers a single Pod. [Runtime profile container definition][profile-containers] · [Patio health endpoint on main][patio-health-route] · [RBG instance readiness behavior][ri-readiness-lifecycle]

<<[UNRESOLVED Request authorization and RI write interface]>>
The final request authorization mechanism, result write interface, label key, enablement mechanism, and observer permissions remain under review. The first integration test prioritizes verifying that Patio can write the agreed result key on its own RI with restricted permissions. If the existing interface cannot enforce those permissions, reject stale operations, or support recovery after a restart, evaluate having the control plane verify Patio's report before writing the RI. [Request delivery and RI write-back options](#request-delivery-and-ri-write-back) · [Label Key and Enablement](#label-key-and-enablement)
<<[/UNRESOLVED]>>

### Test Plan

- [x] We understand that maintainers of the relevant components may require updates to existing tests before accepting changes that implement this enhancement, to ensure the code is sufficiently reliable.

##### Prerequisite testing updates

For the first slice, `test/envtest/testutil` starts etcd, kube-apiserver, and the RBG controller. The envtest cases simulate the kubelet reporting container status and a new `ImageID`, then wait for `InPlaceUpdateReady=True`. The earlier prototype used the default immediate update strategy and did not wire in admission webhooks. It verified controller writes to existing Pods. Existing RBG mutating webhooks target RBG custom resources. [Source review][review-cheyang]

##### Unit tests

- Compare template metadata from the old and new revisions. Verify that unchanged keys are omitted from the patch and that additions, modifications, and deletions affect only their respective keys. Assert `MetaDataPatch == nil` when only the image changes. Exercise the metadata write path in a separate case that changes a template annotation.
- When the last template annotation is removed, test both an omitted annotation map and an empty map in the new template. Applying the patch must remove only the key dropped from the template and preserve externally managed annotations and in-place update state annotations.

##### Integration tests

**Existing evidence.** The development envtest prototype covered reconciliation, preservation of external annotations, and immediate in-place updates. In the test that updates the image and a template annotation, replacing the old template metadata with an empty `ObjectMeta` when generating the patch caused the external label assertion to fail. This mutation check covered that test case alone. Development testing also reproduced the removal of the entire map after deleting the last template annotation on the same Pod UID and used the patch library to verify per-key deletion semantics. These tests still need to be rerun against RBG `v0.9.0-alpha.5`.

**Remaining regression tests for the first slice.** After scale-out, verify that the original Pod UID and externally managed keys are preserved and that new replicas get their initial values from the template. After deleting and recreating a Pod with the same name, verify its new UID and initial template values. External annotations from the previous Pod must not carry over. When updating both the image and a template annotation, verify that both take effect on the same UID. Wait for the simulated kubelet status to advance, then recheck external keys. Also test the second write after the grace period, `onlyUpdateRevision`, and removal of the last template annotation. Verify the per-key fix for immediate updates and newly queued delayed updates, checking the state annotations during the update and the external keys after it completes.

**RI propagation still to be verified.** Test repeated reconciliations, concurrent in-place updates, stale operations, and replacement of a Pod with the same name and a new UID. Only the current Pod whose identity matches the operation may receive the value authorized for publication, with other externally managed keys preserved. For existing workloads that have not enabled the joint feature, compare rendered templates, RoleInstanceSet revisions, Pod revision hashes, and Pod UIDs before and after a controller upgrade. Verify that the upgrade triggers no workload rollout.

##### e2e tests

**Pending Kubernetes router retests.** Rerun #53570 with the same fake engine on a build of `sgl-router` that includes the fix from #54097. Record the router artifact and Kubernetes version. Use the published `v0.1.0` image results as the baseline and check final membership logs, the `sgl_router_workers` metric, and the resolved port for both paths. [Reproduction steps][router-live-role-issue] · [Fix PR][router-live-role-fix]

- **Re-entry after withdrawal.** Cover Prefill → Decode → Prefill from a Prefill launch and Decode → Prefill from a Decode launch. Confirm withdrawal of the old member before restoring readiness each time. After convergence, the same Pod UID appears only in the target role pool. When switching to Prefill, the resolved bootstrap port must match the worker's listening port.
- **Reprobe while continuously ready.** Use a manually managed EndpointSlice, keep `ready=true`, and simulate Decode → Prefill. Observe the reprobe triggered by the missing bootstrap port. Confirm that the same UID stays in the Prefill pool and that the resolved port matches the worker's listening port and remains correct on subsequent probes.

Then validate Patio in a cluster with kubelet, using a pinned build of `sgl-router` and an observable fake engine. Verify that Patio returns `/ready=503` at startup or after a restart and restores readiness only after verifying the current operation and instance. During switching, verify that kubelet updates Pod `Ready` based on the probe and that the liveness probe continues to succeed. `/ready` can return `200` only after the new label takes effect and none of the old Service's EndpointSlices still contain the UID. Cover controller and Patio restarts, stale acknowledgments, same-name Pods with a new UID, engine process replacement, and unreachable traffic entry points. Verify the P/D Service and EndpointSlice selectors, filtering of `ready=false`, and convergence across multiple slices and traffic entry points. [Router membership updates](#how-router-membership-changes) · [Routing review][review-cheyang]

On the selected release combination, use an engine and KV backend that support role switching to complete Prefill → Decode → Prefill on the same Pod UID and engine process in a GPU environment. Verify each stage of the flow, including the actual suspension of dispatch, draining of in-flight requests and KV transfers, engine health and live role, label publication, withdrawal from the old EndpointSlices, restoration of readiness, admission to the target pool, and inference results correlated by request ID. When switching back to Prefill, verify the bootstrap port and a real KV transfer. Cover an engine that is still busy or fails to switch, call timeouts, Patio restarting before writing back the result, and unreachable traffic entry points. This is part of the later joint validation. The existing evidence for the first slice comes from local metadata validation. [Switch flow](#switch-flow) · [Upstream engine validation][sglang-pr]

### Graduation Criteria

#### Alpha

- Maintainers accept the RBG metadata contract and confirm the scope of the first slice, including whether it contains the proposed annotation fix.
- Regression tests run in CI and cover immediate updates, the second write after the grace period, and revision-only updates. Each case must demonstrate that it detects overwritten external values.
- Publish the contract documentation and a v1alpha2 example that lets readers set initial values in a Pod template, modify custom keys on an existing Pod, and verify the initial values after recreation.

#### Beta

- The switcher selected by the community implements traffic withdrawal, draining, role switching, republication, and failure recovery with the required permissions.
- Bidirectional switching tests pass on the selected `sgl-router` release combination and a supported backend. Verify agreement among the Pod serving-role label, EndpointSlice readiness, the live engine role, and actual router pool membership.
- Document and test the edge case of changing a template value while the workload is running.
- Document the interaction between scale-in and role switching and explain how to preserve the role balance during scale-in.

#### GA

- At least two independent deployments use runtime switching throughout a full RBG release cycle. Evidence shows that Pods in the pool receive traffic according to their published `prefill` or `decode` role before and after an RBG upgrade, and that [#541][issue-541] receives no reports of labels reverting to their original values.
- Sustained runs on a supported backend reproduce stable switches back to the original role. CI reproduces the upstream result of 100 consecutive switches at least once.
- The selected switcher publishes switch success rate and switch duration metrics, and at least one operator uses them for alerting to demonstrate that the SLIs below are observed in practice.

#### Deprecation

The first slice uses the existing API, CRDs, and in-place update workflow. No fields or interfaces are scheduled for deprecation.

### Upgrade / Downgrade Strategy

The first slice uses the existing API and CRDs. The proposed per-key deletion fix applies to metadata patches newly generated by a controller version that includes the fix, covering immediate updates and newly queued delayed updates. Grace-period update plans queued before an upgrade still execute with the saved patch. Legacy whole-map deletion records lack the original set of template keys. After a downgrade, the controller generates new patches according to the older rules. Owners must restore already lost external values from their original sources.

For the later RI propagation design, upgrades should preserve templates, revisions, and Pod UIDs for workloads that have not enabled the feature. Deploy participating Pods with the appropriate Patio build and probe configuration. Before disabling the feature or downgrading, stop accepting new switch requests and resolve in-flight operations, then update the switcher and its probe configuration according to the workload's rollout strategy. Verify the replacement Pod's engine role, container readiness, and actual router membership.

### Version Skew Strategy

The first-slice fix applies to the existing RBG API and CRDs. See the [Upgrade / Downgrade Strategy](#upgrade--downgrade-strategy) for patch compatibility. Verify versions and capabilities of RBG, the runtime, the engine, the KV backend, and the router for each actual deployment combination used by the joint design.

- The verified engine release baseline for switching is SGLang `v0.5.23` with `--enable-pd-role-switch` enabled and a KV transfer backend with `supports_role_switch`. Start operations only when the deployment supports switching. If the API call fails or the result is unclear after traffic withdrawal, keep traffic withdrawn and verify the actual state. [SGLang v0.5.23 switch endpoint][engine-switch]
- RBG and the selected switcher must use compatible operation records and serving-label propagation semantics. Recovery must identify completed stages from the operation ID, Pod UID, and current process. Fields or API changes needed for the full switch flow depend on the interface design.
- Use the SGLang `v0.5.23` tag to verify the engine interface and router source. The first supported router build and version will be selected separately. Acceptance for that release combination covers EndpointSlice readiness filtering, worker readmission, re-probing for the Prefill bootstrap port, and bidirectional dispatch. [Discovery mode review][review-discovery] · [Re-probing source][sgl-router-discovery]

## Production Readiness Review Questionnaire

### Feature Enablement and Rollback

The proposed annotation fix takes effect with the controller version that delivers it. How to enable the joint switching feature is still under review. Before disabling it, resolve in-flight switches, then update Patio and its probe configuration as part of the workload rollout. When re-enabling it, verify the engine role and label for the new Pod UID. Confirm actual router membership once the probe succeeds again. [Component responsibilities and enablement](#switcher-placement) · [Upgrade / Downgrade Strategy](#upgrade--downgrade-strategy)

### Rollout, Upgrade and Rollback Planning

Rollback signals for the first slice include loss of external annotations or update state annotations on the same Pod UID, and in-place updates that remain incomplete for an extended period. Patches queued before an upgrade still execute as stored. The full upgrade and rollback paths still need validation. [Upgrade / Downgrade Strategy](#upgrade--downgrade-strategy) · [Test Plan](#test-plan)

### Monitoring Requirements

Use the Pod UID and operation ID to correlate the Pod label, Patio `/ready`, Pod `Ready`, the P/D Services' EndpointSlices, actual router membership, the live role from `/model_info`, and request IDs. Planned measurements include switch success rate, time spent in each stage, the number of instances withdrawn but not readmitted, and how long the engine role and router pool membership disagree. Set latency and timeout targets after measuring the selected deployment. [Switch completion criteria](#switch-flow)

### Dependencies

The joint switch flow uses the Kubernetes API and kubelet to project the request and serving role. It depends on Patio, SGLang and a KV backend that support role switching, and `sgl-router` discovering workers through EndpointSlices. The target release combination must resolve live role and port detection when the router readmits a worker or encounters a missing Prefill port. Verify it with traffic in both directions. [Version Skew Strategy](#version-skew-strategy) · [Router support boundaries](#how-router-membership-changes)

### Scalability

The first slice uses existing update paths. The joint switch flow adds RI writes, Pod metadata updates, and calls to the engine and router. Call volume, latency, and resource overhead still need measurement in the selected integration mode.

### Troubleshooting

Use the operation ID and Pod UID to check Patio `/ready` and Pod `Ready`. Then check the old EndpointSlices' readiness, whether each entry point has stopped dispatching, engine drain and live role, the new label, whether the UID has been removed from the old Service's EndpointSlices, and whether the target pool receives traffic. If the control plane or an actual traffic entry point cannot be verified, keep the instance withdrawn and first check the active operation and current process. If metadata is lost, compare the old and new ControllerRevisions and inspect the actual patch. [Switching and recovery](#switch-flow) · [Metadata update path](#why-externally-written-values-survive)

## Implementation History

- 2026-11-17. Submitted the `provisional` KEP and the first-slice regression plan. [Original issue][issue-541]
- 2026-11-22. The public draft clarified the coverage of externally managed keys and the conditions for withdrawing traffic. It also proposed per-key deletion when the last template annotation is removed. [Metadata review][review-keys] · [Routing review][review-cheyang]
- 2026-11-25. The Chinese working draft added an end-to-end design spanning the RI, Patio, and the router, based on the review and the proposal author's response. The request representation, RI write ownership, and supported integrations remain open. [Joint design review][review-co-design] · [Scope confirmation][scope-reply]
- After the November 25, 2026 biweekly meeting, the proposal adopted EndpointSlice discovery for the first joint validation scenario and updated serving readiness, publication order, and component responsibilities.

## Drawbacks

- A complete switch coordinates several asynchronous components. The target instance temporarily leaves its serving pool. An unreachable router or a failed engine rebuild can extend that window.
- RBG, Patio, SGLang, and the router can be upgraded independently. Each supported combination needs separate verification of versions and membership protocols.
- Continuous RI propagation, persistent operation records, and restart recovery require new behavior. The chosen interface determines how to verify permissions, control-plane handoff, and the impact on existing workloads.

## Alternatives

### Request Delivery and RI Write-Back

The first joint validation uses an RI request annotation to carry the operation ID, target role, RI UID, and target Pod UID. The RI controller projects the request to the matching Pod, and Patio reads it through a Downward API volume. Progress is bound to the current engine process. Patio's readiness probe controls whether the instance can receive new requests, and the label identifies the role authorized for publication. Direct HTTP or RPC initiation remains an alternative for later evaluation. [Component responsibilities](#switcher-placement)

| RI write ownership | Trade-offs and recovery |
| --- | --- |
| **Evaluate Patio writing to its own RI with restricted permissions first** | Patio verifies the operation and process before conditionally updating the agreed result key. After restart, it rereads the same RI and resumes. Verify per-instance identity, denial of cross-RI writes, key-level restrictions on the same object, rejection of stale results or results targeting a replacement UID, and handling of concurrent writes. Native RBAC `resourceNames` can scope access by object name. Key-level restrictions require admission validation or an equivalent mechanism. [Kubernetes RBAC][rbac-resource-names] · [Patio acknowledgment proposal on main][patio-lifecycle] |
| The control plane verifies results and writes the RI | Patio reports engine results over an authenticated channel. The control plane durably records the report and verifies the active operation, UIDs, and engine process before writing the RI. After restarting, Patio queries the accepted progress or resubmits the report with the same operation ID. [RI permissions in the RBG control plane][ri-rbac] |

In both options, the RI controller projects the authorized new role to the matching Pod. If the engine has reached the target role and the RI still records the previous published value, keep the instance unready, verify the current operation and the same engine process, then write the missing result. First verify that existing metadata supports authorization, conditional updates, and recovery. Use the results to determine whether a separate interface or typed fields are required. [Switching and recovery](#switch-flow)

### First Supported Router and Integration Protocol

Prioritize validating `sgl-router` with EndpointSlice discovery. Use two Services for P/D, each selecting members by the Pod serving-role label. Configure the router to match EndpointSlice labels and derive membership from ready endpoints. The switch flow describes the prerequisites and the withdrawal and readmission protocols. Fixed-address configuration can serve as a baseline for the existing topology. [Deployment guide][sgl-rbg-guide] · [Switch flow](#switch-flow) · [Fixed-address example][pd-standalone]

Before the KEP becomes `implementable`, specify the first supported router release combination and verify worker readmission and re-probing when the Prefill bootstrap port is missing. Continue evaluating the upstream approach for the router to read the live role and a valid port, or demonstrate that an alternative flow admits workers to the correct pool in both directions. [Routing review][review-cheyang] · [Discovery review][review-discovery]

### Dedicated readinessGate Managed by the RI Controller

If RBG needs to force traffic withdrawal independently, or a multi-Pod RI needs to control a target Pod's serving eligibility independently of `ContainersReady`, preconfigure a dedicated entry in `spec.readinessGates` on participating Pod templates and give the RI controller sole ownership of the corresponding Pod condition. The controller must define when to allow initial traffic, how to recover after a restart, and how to handle invalidated external status reports. Kubelet still computes Pod `Ready`. Switching still requires verification that the router has stopped dispatching and that work has drained. [Kubernetes Pod readiness][k8s-readiness-gate] · [RBG Pod status permissions][rbg-pod-status] · [RBG RoleInstance phase calculation][ri-phase-readiness]

### Including the Annotation Fix in the First Slice

Both options can deliver the RBG metadata regression suite and the GPU-free v1alpha2 example independently, using the existing API and CRD. Including the per-key deletion fix is recommended so the metadata contract covers removal of the last template annotation. If the fix is tracked separately, the first-slice documentation must describe the whole-map deletion exception, and the fix and its regression coverage are delivered separately. [Metadata defect and proposed fix](#why-externally-written-values-survive) · [Test plan](#test-plan)

### Switcher Placement and Cross-Repository Responsibilities

- **Patio sidecar.** For the first joint validation, Patio in the same Pod reads the request from a volume, verifies that dispatch has stopped and work has drained, switches the engine, and writes or reports the result using the selected authorization model. It supports recovery after restart.
- **External switcher on the platform.** A platform that already observes live traffic and membership and can reach the target engine can coordinate switching centrally. Verify authentication and engine access, the criteria for withdrawing traffic and draining, membership confirmation, and restart recovery. [Original issue][issue-541]

In both placements, the RI controller projects to the matching Pod. RI write ownership is chosen independently from the options above. Three other approaches provide a comparison. Having RBG call the engine directly couples the controller to the engine protocol and recovery logic. Recreating the Pod is a replacement path that reloads weights and reallocates the KV pool. Fixed roles are suitable for providing baseline capacity. Dynamic rebalancing requires the same loaded instance to change roles. [Joint design review][review-co-design] · [Fixed-address example][pd-standalone]

### Label Key and Enablement

An RBG-defined key reduces deployment configuration. Selectors that already depend on another key would need to migrate. Letting the workload author specify one key preserves existing selectors, provided the RI controller, Patio, and any router that selects on labels use the same validated key. Either choice can be enabled explicitly per role. Enablement can use existing configuration or a new field. Verify across upgrades that templates, revisions, and Pod UIDs stay the same for workloads that have not enabled the feature. [Original issue][issue-541] · [The contract](#the-contract)

### First Validation Deployment and Future Support Boundaries

Use the selected router, version, and integration mode for the first joint validation. Acceptance requires Prefill → Decode → Prefill on the same Pod UID with traceable requests. A fake engine can verify the routing protocol in advance. SGLang `v0.5.23` also offers `prepare_only` as a candidate preflight check. Use a target that differs from the current role and include the parameters for the real switch. A request for the current role may return before checking whether the engine is idle. Verify independently that dispatch has stopped and that in-flight requests and KV transfers have drained. Verify that the engine process can be identified within a single Pod UID. If multiple Pods per RI are supported, define UID binding, withdrawal, and publication for each member, as well as the completion condition for the group. [End-to-end tests](#e2e-tests) · [Engine preflight and idle checks][engine-switch]

## Infrastructure Needed

- **First RBG slice.** Use existing patch-level tests and envtest to pin the metadata contract. Verify the annotation fix if it is included. Deliver a GPU-free v1alpha2 example. The milestone is subject to maintainer confirmation.
- **Later joint validation.** Bidirectional acceptance requires a cluster with kubelet, a chosen router version, SGLang and a KV backend that support switching, GPU resources, and traceable live inference traffic. A fake engine can be used to validate label projection and membership changes in advance. [Test plan](#test-plan)

[rbg-release]: https://github.com/sgl-project/rbg/releases/tag/v0.9.0-alpha.5
[sglang-release]: https://github.com/sgl-project/sglang/releases/tag/v0.5.23
[issue-541]: https://github.com/sgl-project/rbg/issues/541
[sglang-pr]: https://github.com/sgl-project/sglang/pull/28403
[instance-scale]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/sync/instance_scale.go
[pod-inplace-defaults]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/inplace/pod/inplaceupdate/inplace_update_defaults.go
[engine-runtime-example]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/examples/basic/engine-runtime/engine-runtime-profile.yaml
[instance-core]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/core/instance_core.go
[instance-utils]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/utils/instance_utils.go
[pod-inplace]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/inplace/pod/inplaceupdate/inplace_update.go
[pd-standalone]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/examples/inference/pd-disagg-standalone.yaml
[review-cheyang]: https://github.com/sgl-project/rbg/pull/596#pullrequestreview-5950426443
[review-discovery]: https://github.com/sgl-project/rbg/pull/596#discussion_r4608875131
[review-drain]: https://github.com/sgl-project/rbg/pull/596#discussion_r4599348128
[review-keys]: https://github.com/sgl-project/rbg/pull/596#discussion_r4599348121
[stateful-scale]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstanceset/statefulmode/stateful_instance_set_control.go#L493-L525
[review-co-design]: https://github.com/sgl-project/rbg/pull/596#issuecomment-7100569013
[scope-reply]: https://github.com/sgl-project/rbg/pull/596#issuecomment-7138032847
[ris-labels]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstanceset_reconciler.go#L344-L353
[ri-labels]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstanceset/statefulmode/stateful_instance_set_utils.go#L146-L170
[profile-doc]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/doc/features/engine-runtime.md#profile-mutability
[profile-containers]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/api/workloads/v1alpha2/clusterengineruntimeprofile_types.go#L30-L37
[engine-switch]: https://github.com/sgl-project/sglang/blob/v0.5.23/python/sglang/srt/disaggregation/role_switch.py#L43-L146
[engine-switch-http]: https://github.com/sgl-project/sglang/blob/v0.5.23/python/sglang/srt/entrypoints/http_server.py#L1635-L1649
[engine-health]: https://github.com/sgl-project/sglang/blob/v0.5.23/python/sglang/srt/entrypoints/http_server.py#L721-L785
[engine-live]: https://github.com/sgl-project/sglang/blob/v0.5.23/python/sglang/srt/entrypoints/http_server.py#L803-L887
[sgl-router-discovery]: https://github.com/sgl-project/sglang/blob/v0.5.23/sgl-router/src/workers/manager.rs#L526-L566
[sgl-rbg-guide]: https://github.com/sgl-project/sglang/blob/v0.5.23/docs/docs/references/multi_node_deployment/rbg_pd/deepseekv32_pd.mdx?plain=1#L485-L515
[ri-rbac]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/config/rbac/role.yaml#L161-L179
[ri-watch]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/internal/controller/workloads/roleinstance_controller.go#L67-L72
[ri-revision]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/revision/instance_revision.go#L147-L164
[rbac-resource-names]: https://v1-34.docs.kubernetes.io/docs/reference/access-authn-authz/rbac/#referring-to-resources
[patio-lifecycle]: https://github.com/rolebasedgroup/inference-engine-runtime/blob/main/proposals/0014-event-handling-and-callback-mechanism/README.zh-CN.md#L261-L270
[patio-health-route]: https://github.com/rolebasedgroup/inference-engine-runtime/blob/main/src/patio/api/server_router.py#L29-L33
[rbg-pod-status]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/internal/controller/workloads/rolebasedgroup_controller.go#L149-L150
[rbg-topology-service]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/svc_reconciler.go#L103-L121
[ri-phase-readiness]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/instance_reconciler.go#L430-L455
[ri-readiness-lifecycle]: https://github.com/sgl-project/rbg/blob/v0.9.0-alpha.5/pkg/reconciler/roleinstance/instance_status.go#L620-L640
[sgl-slice-classify]: https://github.com/sgl-project/sglang/blob/v0.5.23/sgl-router/src/discovery/k8s.rs#L23-L49
[sgl-slice-ready]: https://github.com/sgl-project/sglang/blob/v0.5.23/sgl-router/src/discovery/k8s.rs#L90-L173
[sgl-slice-union]: https://github.com/sgl-project/sglang/blob/v0.5.23/sgl-router/src/discovery/k8s.rs#L209-L264
[sgl-port-retry]: https://github.com/sgl-project/sglang/blob/v0.5.23/sgl-router/src/workers/manager.rs#L247-L267
[router-live-role-issue]: https://github.com/sgl-project/sglang/issues/53570
[router-live-role-fix]: https://github.com/sgl-project/sglang/pull/54097
[k8s-slice-ready]: https://v1-34.docs.kubernetes.io/docs/concepts/services-networking/endpoint-slices/#ready
[k8s-readiness-probe]: https://v1-34.docs.kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/#define-readiness-probes
[k8s-readiness-maintenance]: https://v1-34.docs.kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#when-should-you-use-a-readiness-probe
[k8s-readiness-gate]: https://v1-34.docs.kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-readiness-gate
[downward-volume]: https://v1-34.docs.kubernetes.io/docs/tasks/inject-data-application/downward-api-volume-expose-pod-information/#store-pod-fields
