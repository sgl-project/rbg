# Engine Runtime Profile

ClusterEngineRuntimeProfile is a cluster-scoped CRD that defines reusable sidecar, init-container, and volume configurations, plus an additive container patch that can modify existing role containers. These profiles can be injected into role pods, enabling consistent runtime dependencies across multiple RoleBasedGroups.

## Overview

Engine runtime profiles are useful for:
- **GPU Driver Injection**: Automatically inject GPU driver init containers
- **Monitoring Sidecars**: Add Prometheus exporters or logging agents
- **Shared Dependencies**: Common runtime libraries across all inference pods
- **Consistent Configuration**: Same sidecar configuration for all roles

## Common recipes

- **Inject a sidecar everywhere** — reference the profile with `profileName` only. Under `customComponentsPattern` and `standalonePattern` the fragments reach every component; under `leaderWorkerPattern` they reach the leader only — the pattern's default component set. See [Using Engine Runtime Profiles](#using-engine-runtime-profiles).
- **Scope delivery to one component** — add `component: <name>` to the reference. The fragments land only in that component's pods; every other component — of the same role or the same profile — is untouched. Under `customComponentsPattern` the name is a declared component (see the [custom-components example](../../examples/basic/engine-runtime/engine-runtime-custom-components.yaml)); under `leaderWorkerPattern` it is `leader` or `worker`; under `standalonePattern` it is the role's own name.
- **Wrap the engine command** — profile-side `/command/0` inserts prepend to the target's declared `command` (in [reverse order](#profile-side-patches) for multi-element prefixes); the role declares `command` and re-declares the image's default arguments through `args`. See [Patch grammar](#patch-grammar).
- **Add env or mounts to the engine container** — list the container in `targetContainers` and write the change as the entry's `extraPatches` (all five roots, any index), or let the profile's `containerPatches` fire at it. See [Consent and targets](#consent-and-targets-the-reference-side).
- **Migrate from the legacy `containers` merge** — replace `engineRuntimes[].containers` env/args appends with `targetContainers[].extraPatches` entries: one grammar for every modification, precise addressing into init containers and volumeMounts too. See [Migrating from the legacy `containers` merge](#migrating-from-the-legacy-containers-merge).

## ClusterEngineRuntimeProfile CRD

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: ClusterEngineRuntimeProfile
metadata:
  name: nvidia-runtime-profile
spec:
  initContainers:
    - name: gpu-driver-init
      image: nvidia/gpu-driver:init
      command: ["/bin/sh", "-c", "echo 'GPU driver initialized'"]
      volumeMounts:
        - name: gpu-lib
          mountPath: /usr/local/lib/gpu
  containers:
    - name: gpu-monitor
      image: nvidia/gpu-monitor:latest
      ports:
        - containerPort: 9090
          name: metrics
      resources:
        requests:
          cpu: "100m"
          memory: "128Mi"
  volumes:
    - name: gpu-lib
      emptyDir: {}
```

### Key Fields

| Field | Description |
|-------|-------------|
| `initContainers` | Init containers to inject |
| `containers` | Sidecar containers to inject |
| `volumes` | Volumes to inject |
| `containerPatches` | The profile-side patch list: **target-less** ordered entries — each sets exactly one patch field, today `jsonPatch`, a standard RFC 6902 `add`-only op — every entry firing at each `targetContainers` address a referencing `engineRuntimes[]` entry lists, in list order. Optional, 1–32 items |

### `updateStrategy` (deprecated)

`updateStrategy` is deprecated in both served versions: it was accepted and never consumed, and immutability (below) removes the surface it would have governed — a referenced profile's `spec` cannot change, so there is no *when does a change reach existing workloads* question left to own. The field stays accepted for stored objects (enum `NoUpdate`/`RollingUpdate`, default `NoUpdate`, the `Deprecated:` marker rendered into the OpenAPI schema) and is removed at the next API version boundary alongside `injectContainers`. Profile revisions are published as new profiles; see [Profile Mutability](#profile-mutability).

## Container Patches

Both sides of the model share one patch grammar, RFC 6902 JSONPatch applied to a rendered container at render time. `containerPatches` is the **profile** side: target-less entries — a cluster-scoped publisher cannot know consumer container names — each firing at every address a referencing role lists. The **role** side rides the same reference: each `targetContainers` entry both consents to the profile's patches at one named container and carries the role's own `extraPatches` for that same container, landing after the profile's.

### Patch grammar

Every patch entry sets exactly one patch-format field — `jsonPatch` is the only one today; a future format joins as a sibling field. The `jsonPatch` field carries RFC 6902, `add`-only:

- `op` must be `add` (schema-enumerated; `replace` is a reserved value, not implemented).
- `path` is an RFC 6901 pointer **relative to the target container**, restricted to element pointers — `<root>/<element>`, where `<element>` is `-` (append) or a numeric index (insert) — under exactly five allowed roots:

| root | container field | value type |
|---|---|---|
| `/command` | `command` | string |
| `/args` | `args` | string |
| `/env` | `env` | corev1.EnvVar with a unique `name` |
| `/volumeMounts` | `volumeMounts` | corev1.VolumeMount |
| `/securityContext/capabilities/add` | `capabilities.add` | string |

- `value` is the JSON value to insert, in the shape of the path's element — a string for argv and capability elements, an `EnvVar` object for `/env`, a `VolumeMount` object for `/volumeMounts`. It is accepted as arbitrary JSON at write time and unmarshalled into the concrete corev1 type at render time; a mismatched shape is a render error attributed to the patch author's object.

**The root allowlist is side-asymmetric.** Profile-side entries may address `/env`, `/volumeMounts`, and `/command/0` only. `/args` (any element), `/command/<i>` with `i > 0`, and `/securityContext/capabilities/add` are role-side-only roots: a profile-side entry addressing one is a render error attributed to the profile. The split follows where the knowledge sits — kubelet concatenates `command` and `args` into one argv, and where the split falls is the role author's convention, invisible to the publisher; `/env` and `/volumeMounts` are name-addressed and shape-free, and `/command/0` (a boundary operation on the concatenated argv) is identical under every convention, which makes it the profile side's only argv vehicle. Role-side entries keep all five roots at any index — their author wrote the shape.

### Profile-side patches

```yaml
spec:
  containerPatches:
    - jsonPatch:
        op: add
        path: /env/-
        value: {name: NCCL_DEBUG, value: INFO}
    - jsonPatch:
        op: add
        path: /volumeMounts/-
        value: {name: gpu-lib, mountPath: /usr/local/lib/gpu, readOnly: true}
    - jsonPatch:
        op: add
        path: /command/0
        value: bash
```

Multiple `/command/0` head-inserts stack with the **later** rule ending up **leftmost** in the argv, so a multi-element wrapper prefix is written in reverse order — the **reverse-order wrap convention**:

```yaml
spec:
  containerPatches:
    # final argv: [/opt/ik/wrap, --, exec, <original command...>]
    - jsonPatch: {op: add, path: /command/0, value: exec}
    - jsonPatch: {op: add, path: /command/0, value: --}
    - jsonPatch: {op: add, path: /command/0, value: /opt/ik/wrap}
```

A `/command/0` insert requires the target container to **declare `command`**: the insert would
otherwise create one, silently discarding the image's ENTRYPOINT, so the renderer rejects it with
an error naming the container and asking for the declaration. Declaring `command` in Kubernetes
replaces the image's ENTRYPOINT *and* drops its default Cmd — a container whose image carried
default arguments (`nginx -g 'daemon off;'`) re-declares them through `args`, which kubelet
concatenates after `command` into one argv. The same opt-in rule guards `/args`: an append onto a
container declaring neither `command` nor `args` is rejected, since it would drop the default
Cmd's arguments the container never opted out of.

### Consent and targets: the reference side

Patches fire only where the role consents. A reference's `targetContainers` organizes its container surface **per container**: one entry per container the reference touches, keyed by `name` — role-declared or profile-declared. Listing a name is the **consent**: the profile's `containerPatches` fire at that container, and the entry's own `extraPatches` carry the role's patch rules for that same container, landing after the profile's. Consent, address and the role's own patches sit in one place, and removing the reference leaves no residue in the role template.

```yaml
engineRuntimes:
  - profileName: nvidia-runtime-profile
    component: worker              # targetContainers requires component
    targetContainers:
      - name: inference-engine      # role-declared; listing = consent
        extraPatches:               # the role's own rules for this container
          - jsonPatch:
              op: add
              path: /securityContext/capabilities/add/-
              value: SYS_RESOURCE
```

Rules that bound the reference side:

- `targetContainers` **requires** `component` — the admission webhook's shared validation rejects the list without a named component at write time, with one exemption: under `standalonePattern` the pattern has exactly one component named after the role, so a component-less reference carrying `targetContainers` is exactly as scoped as `component: <role name>` — same effective set, same ownership. The patch dimensions always operate on the one named component; the pattern's default component set (absent `component`) is exclusively the pod-level-injection compatibility path.
- The list is a map keyed by `name`, so the apiserver rejects a container listed twice at write time.
- An entry name resolving to a container injected only by a *different* reference or profile is a render error; a name colliding with a profile-declared container that the role's own template also declares resolves to the role-owned container.
- Entries may name init containers as readily as sidecars — the grammar distinguishes targets by name, not by kind.
- **Unaimed patches**: if no `targetContainers` entry of the reference names a container the role declares — either because the reference lists no `targetContainers`, or because every entry it lists targets profile-declared containers — while the profile declares `containerPatches`, the patches fire nowhere, the render **succeeds**, and an `UnaimedContainerPatch` warning event is recorded — a profile gaining `containerPatches` cannot break a pre-existing referencing workload.

### `component`

| pattern | `component` absent | `component` present |
|---|---|---|
| leaderWorkerPattern | `{leader}` only (main's worker-side sidecar skip) | `{component}` |
| customComponentsPattern | all declared components | `{component}` |
| standalonePattern | the single implicit component | the **role's own name** — a standalone component is named after the role, so any other name is a render error |

`component: worker` under leaderWorkerPattern is new capability, not a narrowing: it reaches a component main's default never touches. One reference names at most one component; a role consumes the same profile in several components through several references with the same `profileName`. Two references of the same profile whose effective component sets intersect are a render error (scope ownership) — the one legal mix under leaderWorkerPattern is an absent-`component` reference next to `component: worker`.

`injectContainers` is inert: the field predates this consent model, nothing reads it, its values are accepted and ignored, and it is removed at the next API version boundary.

## Using Engine Runtime Profiles

In RoleBasedGroup, reference the profile via `engineRuntimes` field. A reference that sets only `profileName` delivers the fragments to the pattern's default component set and renders byte-for-byte as before this feature; a reference that also names a `component` narrows the delivery to that component and may carry `targetContainers`:

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: gpu-inference
spec:
  roles:
    - name: prefill
      replicas: 2
      # component absent: fragments inject into the pattern's default
      # component set (leader only under leaderWorkerPattern)
      engineRuntimes:
        - profileName: nvidia-runtime-profile
      leaderWorkerPattern:
        size: 2
        template:
          spec:
            containers:
              - name: prefill-main
                image: inference-engine:latest
                resources:
                  limits:
                    nvidia.com/gpu: "1"

    - name: decode
      replicas: 4
      # component + targetContainers: fragments deliver to the named
      # component; the profile's containerPatches fire at the listed
      # containers, then the entry's extraPatches land after them
      engineRuntimes:
        - profileName: nvidia-runtime-profile
          component: worker
          targetContainers:
            - name: decode-main
              extraPatches:
                - jsonPatch:
                    op: add
                    path: /env/-
                    value: {name: GPU_WRAPPER_SITE, value: /opt/gpu/site}
      leaderWorkerPattern:
        size: 2
        template:
          spec:
            containers:
              - name: decode-main
                image: inference-engine:latest
                resources:
                  limits:
                    nvidia.com/gpu: "1"
```

### engineRuntimes Configuration

| Field | Description |
|-------|-------------|
| `profileName` | Name of the ClusterEngineRuntimeProfile to use (required) |
| `component` | Component the reference scopes to: `leader` or `worker` under leaderWorkerPattern, a declared component name under customComponentsPattern, the role's own name under standalonePattern. Absent, the fragments (and the legacy `containers` merge) deliver to the pattern's default component set — the leader only under leaderWorkerPattern, every declared component under customComponentsPattern, the single role-named component under standalonePattern. Required whenever `targetContainers` is set, except under standalonePattern, where a component-less reference carrying `targetContainers` is scoped to the role's own name |
| `targetContainers` | One entry per container this reference touches: the `name` is the consent to the profile's `containerPatches` at that container and the address of the entry's own `extraPatches`. Role-declared or profile-declared names, containers and init containers alike; requires `component` (the standalonePattern exemption above); duplicate names rejected at write time |
| `containers` | Legacy: role-provided env/args appended to profile-declared containers, within the reference's component scope; superseded by `targetContainers[].extraPatches` — see Migrating from the legacy `containers` merge below |
| `injectContainers` | Inert: accepted and ignored, nothing reads it; removed at the next API version boundary |

### EngineRuntimeTargetContainer

| Field | Description |
|-------|-------------|
| `name` | The rendered container this entry addresses (required): role-declared or profile-declared. Listing the name is the single toggle — it consents to the profile's patches at that container *and* fixes where the entry's `extraPatches` land |
| `extraPatches` | The role's own RFC 6902 patch rules for this entry's container, applied in list order after the profile's `containerPatches` — all five roots at any index. Optional, 1–32 items |

## Injection Behavior

When a role references an engine runtime profile, delivery follows the reference's scope: the named `component`, or the pattern's default component set when `component` is absent — decided per render path, i.e. which templates carry the sidecar injector:

| render path | templates receiving pod-level injection |
|---|---|
| RoleInstanceSet, standalonePattern or customComponentsPattern | every component template |
| RoleInstanceSet, leaderWorkerPattern | the leader template only (the worker chain omits the sidecar injector) |

v0.10.0 and later render every role the controller still reconciles as a RoleInstanceSet, so the table above covers every supported workload. The deprecated Deployment, StatefulSet, and LeaderWorkerSet backends were removed; see [v1alpha1 to v1alpha2 migration](../migration-v1alpha1-to-v1alpha2.md) for their historical behavior. A role that still stores a non-RoleInstanceSet selector is frozen by preCheck before any rendering; migrate it before profile injection can resume. Under leaderWorkerPattern, `component: worker` is new capability, not a narrowing: it reaches a component the default never touches.

Application order, per rendered component template:

1. **Pod-level injection** — init containers, sidecars and volumes from the profile, append-if-missing keyed by name, per reference in `engineRuntimes` list order
2. **Legacy `containers` merge** — role-provided env/args appended to profile-declared containers, interleaved per reference (immediately after that reference's stage-1 append) within the reference's effective scope
3. **Profile-side `containerPatches`** — the profile's target-less rules fire at every listed `targetContainers` address, for every reference covering the component in `engineRuntimes` list order; profile-side roots only (`/env`, `/volumeMounts`, `/command/0`)
4. **Role-side `extraPatches`** — each entry's own rules for its container, in the same reference order, all five roots at any index, applied last — what the role writes lands where it is written

Stages 1 and 2 are interleaved per reference; the two patch passes are phased by author — stage 3 completes for every covering reference before stage 4 begins for any of them — so a later reference's profile-side insert can never land ahead of an earlier reference's role-side insert. Role patches land last: a role-side `/command/0` insert is the rendered command's index 0, and a role-side command-root insert landing ahead of a profile-side one on the same container emits an `EngineRuntimeWrapShadowed` warning event rather than failing, so the wrap shadowing is never silent.

The patch passes (stages 3–4) run **after** the built-in env injectors, which deduplicate-and-reorder env entries across every container of the template: running last keeps the patch grammar the only writer of the entries it appends. The `RBG_` env prefix belongs to the controller's own injection — a third ownership class, neither role nor profile content — and a patch entry on either side creating an `RBG_`-prefixed name is a render error; the same reservation covers a volumeMount naming the controller's `rbg-cluster-config` volume.

### Duplicate names and cross-profile collisions

- **Env names resolve by position, not by refusal.** Kubernetes applies a container's env list in order and the last same-named entry wins. A **role-side append of an existing name is the override gesture** — it lands last and wins positionally, the same override the legacy `containers[].env` merge performs. A **profile-side rule may only default**: an entry for a name the target already carries must land *ahead* of the role-owned entry via `/env/0` head insert, so the role's later entry wins; a profile-side `-` append onto a role-owned name is a render error — profile content never wins a same-name contest with role content. Two entries within one patch list creating the same env name are an error, on both sides. A **legal** insert whose name the target already carries from another source — the role template, another reference, or a different patch side — does not fail: the later entry wins positionally, and an `EngineRuntimeEnvCollision` warning event names the container, the env name, both sources, and the winner. The legacy `containers[].env` merge predates the consent model and does not emit the event.
- **volumeMounts are idempotent only under full-field equality.** A patch mount whose `(name, mountPath)` key matches an existing entry is a no-op only when the unmarshalled `VolumeMount` structs are fully equal — `readOnly`, `subPath`, `subPathExpr`, `mountPropagationMode`, `recursiveReadOnly` compared alongside the key, an absent field and an explicit zero counting as equal. A partial match is a render error attributed to the patch author's object. The same volume at a different `mountPath` is a legitimate second mount; a `mountPath` already used by a different volume name is a render error.
- **Capabilities pass through verbatim, no normalization.** The renderer holds no capability list — a well-formed unknown name passes silently and the runtime decides, exactly as for hand-written pod specs. One form hazard gets a render-time warning event attributed to the role: a name not matching the canonical uppercase form (`SYS_ADMIN`). The forms are not equally dangerous: lowercase works on both containerd and CRI-O — a style warning — while a `CAP_`-prefixed name works only on CRI-O (it normalizes the prefix); containerd silently drops it. A duplicate capability is an idempotent no-op.
- **Cross-profile name collisions.** When two different profiles declare the same container or volume name, the earlier reference wins and the later profile's same-named entry is skipped — a skipped container can be a control the operator believes present, so the skip is surfaced as an `EngineRuntimeNameCollision` warning event. Profile publishers should prefix container and volume names to avoid collisions across publishers.

Any stage error — an unknown target container, a duplicate env name within one list, a mismatched value shape, a profile-side entry addressing a role-side-only root — fails the whole render: the controller emits an `EngineRuntimeRenderFailed` warning event naming the owning side and index; no partially patched template is delivered.

### Migrating from the legacy `containers` merge

The legacy `containers` field remains supported unchanged: full `corev1.Container` objects whose `env` and `args` append into profile-declared containers, every other field silently ignored, within the reference's component scope. It is an imprecise grammar for what was always a patch — its `env` appends are the same override gesture a role-side `extraPatches` `/env/-` entry performs, and its `args` appends are a role-side `/args/-` entry. New role-authored customization should use `targetContainers[].extraPatches`: one grammar for every modification, precise addressing into containers *and* init containers (the legacy merge silently no-ops for init-container targets), and mounts (the legacy merge cannot deliver a volumeMount at all).

## Example: GPU Driver + Monitoring Profile

```yaml
# Step 1: Create the profile
apiVersion: workloads.x-k8s.io/v1alpha2
kind: ClusterEngineRuntimeProfile
metadata:
  name: nvidia-runtime-profile
spec:
  initContainers:
    - name: gpu-driver-init
      image: nvidia/driver-init:latest
      command: ["/install-driver.sh"]
      volumeMounts:
        - name: nvidia-lib
          mountPath: /usr/local/nvidia
  containers:
    - name: dcgm-exporter
      image: nvidia/dcgm-exporter:latest
      ports:
        - containerPort: 9400
          name: metrics
      resources:
        requests:
          cpu: "100m"
          memory: "128Mi"
  volumes:
    - name: nvidia-lib
      emptyDir: {}
  containerPatches:
    - jsonPatch:
        op: add
        path: /volumeMounts/-
        value:
          name: nvidia-lib
          mountPath: /usr/local/nvidia
          readOnly: true

---
# Step 2: Use in RoleBasedGroup
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: inference-with-monitoring
spec:
  roles:
    - name: inference
      replicas: 4
      engineRuntimes:
        - profileName: nvidia-runtime-profile
          # component + targetContainers: fragments deliver to the worker
          # component; the profile's containerPatches fire at the listed
          # container, then the entry's extraPatches land after them
          component: worker
          targetContainers:
            - name: inference-engine
              extraPatches:
                - jsonPatch:
                    op: add
                    path: /env/-
                    value:
                      name: GPU_WRAPPER_SITE
                      value: /opt/gpu/site
      leaderWorkerPattern:
        size: 2
        template:
          spec:
            containers:
              - name: inference-engine
                image: sglang:latest
                resources:
                  limits:
                    nvidia.com/gpu: "1"
```

This results in worker pods with:
- GPU driver init container (with the NVIDIA library volume mounted)
- DCGM exporter sidecar for GPU metrics
- The `inference-engine` container mounting `nvidia-lib` through the consented profile patch, plus the role's own env entry applied after it

The leader component renders from its own template unchanged: the reference's `component` scope keeps both the fragments and the patches out of it.

The example above is illustrative — its images assume GPU nodes. A complete variant of the same
shape verified to run on any ordinary cluster (publicly pullable images, a wrapper the profile's
init container actually installs, and the image's default arguments re-declared through `args`) is
checked in at [examples/basic/engine-runtime](../../examples/basic/engine-runtime/engine-runtime-profile.yaml).

## Profile Mutability

A profile is immutable while referenced. The moment any live RoleBasedGroup, or any RoleBasedGroupSet whose spec embeds the full reference list, carries an `engineRuntimes` entry naming the profile, its `spec` is frozen; labels and annotations stay editable for operational use, and create stays unrestricted (a brand-new profile has no references by construction; the webhook intercepts UPDATE and DELETE only). Delete is closed by the same admission check: the webhook intercepts DELETE and rejects it while a live reference exists, which outside the accepted interleavings below closes the delete + recreate-under-same-name bypass at its first write; inside that interleaving's window the recreate lands on a dangling reference, an outcome named below. There is deliberately no in-use finalizer beside the webhook: with `failurePolicy: Fail` registration, a down or unreachable webhook fails the write closed, and when the webhook configuration is uninstalled the freeze is off entirely — a finalizer would enforce one facet of an abandoned policy, inconsistently. The freeze lifts when the last reference is removed: the profile returns to its pre-adoption freely editable, deletable state.

A publisher who needs to change a referenced profile publishes the revision as a **new profile** — `vllm-runtime-v2` beside `vllm-runtime`; consuming roles migrate their references one at a time, each migration the role author's explicit re-consent to the new content. Nothing orchestrates the migration: the old profile keeps serving unmigrated roles, both versions run side by side as long as the fleet is heterogeneous, and the old profile becomes editable or deletable again once its last reference leaves. Keeping the old profile around is also its own rollback: restoring a reference to it is a role-side edit, subject to the same review as any other.

Enforcement is a ClusterEngineRuntimeProfile validating webhook: on update it compares `old.spec` to `new.spec` and rejects a substantive change while a live reference exists; on delete it rejects while any live reference exists. The webhook entry ships as a release artifact (the chart / `config/webhook/manifests.yaml`) applied at install time; the controller image patches existing webhook configurations (its caBundle) and never creates or restores them, so re-enabling admission after an entry removal means re-applying the configuration, not rolling the image forward alone. For a referenced profile, it consults RoleBasedGroups and RoleBasedGroupSets via an uncached lookup scoped to the objects carrying the reserved `rbg.workloads.x-k8s.io/has-engine-runtimes` label. The label bounds the response to objects labeled as using any engine runtime profile, not the work kube-apiserver does to find them: it still matches the selector against every RoleBasedGroup and RoleBasedGroupSet, in memory from its watch cache or by reading every object from etcd, depending on the Kubernetes and etcd versions ([KEP-531 Profile Mutability](../../keps/531-engine-runtime-profile-injection/README.md#profile-mutability)); the webhook picks out the entries naming the profile itself. Profile writes are rare platform operations, and skipping the informer cache removes the stale-cache variant of the window below. A zero-result scoped lookup is confirmed with the unscoped live lookup before a profile write is admitted, so an unreferenced profile write pays the original cluster-wide cost on top of the scoped lookup's own scan. The RoleBasedGroup and RoleBasedGroupSet admission defaulters maintain the label on every write (treat it as reserved: do not manage it by hand); v1alpha1 writes reach the same webhook through Equivalent matchPolicy. The profile controller backfills the label onto referencing objects written before the label existed; until that backfill converges after an upgrade or restart, the webhook falls back to the unscoped lookup so pre-label references still block writes. A set's group template counts as a reference even at zero replicas, no child RoleBasedGroup required. The rejection names the referencing objects and points to the new-profile workflow. Rejection from the first release, with no warning window, rests on the API stage rather than on a field survey: both served ClusterEngineRuntimeProfile versions are alpha, where the Kubernetes API conventions permit breaking changes without staging, and the profile feature has no known adoption, so no existing reference's editability is expected to change on upgrade.

The backfill is a one-time upgrade write. Before patching, the controller checks whether the mutating webhook would also change `spec`; if so, it skips the object, emits a Warning event, and leaves it unlabeled so admission keeps the unscoped fallback. A later user write heals the stored spec and labels the object through the normal admission path. Repeated patch failures emit one Warning event and keep retrying until the patch succeeds: 30 seconds after the warning, then twice as long after each further failure, up to every 5 minutes. Every patch error except NotFound counts toward that schedule, conflicts and throttling responses included; a change to the object's spec triggers one attempt at once, and if that fails too, the schedule continues where it was, without a second Warning event. A NotFound error means the object was deleted after it was listed, so its retry state is dropped and no retry is scheduled.

Three interleavings of the reference-creation window are accepted; each needs a rare pair — a profile write and a reference creation in flight at once — to coincide inside the uncached lookup's window. First, a role creation genuinely in flight while a profile update passes the check: the update was admitted against a reference-less profile, and the role's first render reads the post-update content — a successful render, indistinguishable from a profile edited before it was ever referenced. Second, the same window against a profile DELETE: the deletion is admitted against a reference-less cluster before the referencing role is stored, and the dangling reference fails its next render exactly as a missing profile does (`EngineRuntimeRenderFailed`) — unless a profile is recreated under the same name first, in which case the dangling reference resolves against the recreated object and the role silently consumes its content, with no render failure and no drift signal (a CREATE is not a spec change on a referenced profile, and the tracking state rebaselines at the current generation). Third, riding the update window: the referencing role is stored and rendered before the update commits, so its later re-renders consume the changed content on a live reference — silent content drift, the accepted residual of the window, with the controller's warning event as the only signal. The controller backstops a missing, misconfigured, or uninstalled webhook: a spec change observed on a referenced profile emits an `EngineRuntimeProfileMutatedWhileReferenced` warning event on that profile — the signal fires on the spec-change paths the webhook did not block, evidence of the webhook's absence rather than silence; the same-name recreate above (a CREATE, not a spec change) is the watch's one blind spot among them.

## Reference Tracking

The controller maintains the reference state in the profile's `status`, as display and detection surface. Rendering never consults it — the render reads `spec` exactly as before, enforcement stays with the webhook, and status is never authoritative.

- `status.referenceCount`: the count of live references (RoleBasedGroups and RoleBasedGroupSet group templates), surfaced as a `REFERENCES` printer column so an operator sees the freeze in `kubectl get` before attempting an edit or a delete.
- `status.referencedGeneration`: the `metadata.generation` at which the profile became referenced, recorded on the none-to-referenced transition and cleared when the last reference leaves. `metadata.generation` increments only on spec changes, so a recorded baseline that no longer matches the live generation is evidence the spec changed since the baseline was recorded: a bypassed write, or a legal edit in a zero-reference window the controller never observed. The baseline is not refreshed while referenced, so the drift stays visible until the reference set drains.
- a `Frozen` condition: `True` while referenced (reason `Referenced`), flipping to reason `SpecChangedWhileReferenced` when `metadata.generation` no longer matches `referencedGeneration`.

The controller writes status only on change, avoiding churn on unrelated reconciles. A bypassed spec edit additionally emits the `EngineRuntimeProfileMutatedWhileReferenced` warning event on the profile, deduplicated on the condition-reason flip so it does not re-fire on every reconcile.

## Warning events and admission errors

If a replica keeps using the unscoped lookup, check its webhook logs for
`Engine runtime label mismatch keeps profile lookups unscoped`. The `kind` and `object`
fields identify the first mismatching RoleBasedGroup or RoleBasedGroupSet by kind and
namespace/name. Each replica logs this at most once every 30 seconds.

Every warning below is emitted on the RoleBasedGroup that owns the reference — except
`EngineRuntimeProfileMutatedWhileReferenced`, which is emitted on the profile itself — and none of
them is fatal to unrelated roles. `UnaimedContainerPatch`,
`EngineRuntimeNameCollision` and `EngineRuntimeEnvCollision` fire on transitions only —
deduplicated while the same configuration persists — as does
`EngineRuntimeProfileMutatedWhileReferenced` (deduplicated on the condition-reason flip).
`EngineRuntimeRenderFailed`, `EngineRuntimeWrapShadowed` and `EngineRuntimeCapabilityFormHazard`
re-fire on every reconcile that re-observes them, by design: a persisting render failure,
shadowed wrap, or risky capability form should keep surfacing. A warning event is
the signal for behavior that is legal but likely unintended; a render failure is always an
`EngineRuntimeRenderFailed` event plus a failed template delivery, never a silent partial patch.

| Event / error | Meaning | What to do |
|---|---|---|
| `EngineRuntimeRenderFailed` | A render-stage rule was violated. The most common triggers: a reference to a profile that does not exist (a typo, or a profile deleted with the webhook bypassed), or a stored object that breaks a write-time rule — presence, vocabulary, overlap — because it was written without the webhook; the resolver re-runs the webhook's validation at render time. The rest: an unknown target container, a duplicate env name within one patch list, a mismatched value shape, a profile-side entry addressing a role-side-only root, a `command` insert onto a container that declares no `command` — the insert would create one and silently discard the image ENTRYPOINT — or an `args` insert onto a container that declares neither `command` nor `args` — the insert would create them and silently discard the image CMD. The message names the offending object — a patch-rule failure also names the owning side and the patch index; no template is delivered. | Fix the owning object named in the event (the profile or the role) — the fielded shape is the one the event's message describes |
| `UnaimedContainerPatch` | No `targetContainers` entry of the reference names a container the role declares — either the reference lists no `targetContainers`, or every entry it lists targets profile-declared containers — while the profile declares `containerPatches`, so the patches fire nowhere. The render succeeds — a profile gaining patches cannot break a pre-existing referencing workload. | Name a role-declared container in some `targetContainers` entry of the reference, or drop the patches |
| `EngineRuntimeNameCollision` | Two different profiles declare the same container or volume name; the earlier reference won and the later profile's entry was skipped — a skipped container can be a control the operator believes present. | Reorder `engineRuntimes` to change the winner, or have the profile publishers prefix container and volume names |
| `EngineRuntimeEnvCollision` | A legal env insert whose name the target already carries from another source; the later entry wins positionally. | Review whether the override is intended; the role's same-named entry is the override gesture |
| `EngineRuntimeWrapShadowed` | A role-side command-root insert lands ahead of a profile-side one on the same container, so the role's wrap shadows the profile's. | Decide which wrap is intended; if both are, merge them into one |
| `EngineRuntimeCapabilityFormHazard` | A capability name not in canonical uppercase form. The two shapes are not equally dangerous: lowercase (`sys_resource`) works on both containerd and CRI-O — the warning is style, not an outage; a `CAP_`-prefixed name (`CAP_SYS_ADMIN`) works only on CRI-O (it normalizes the prefix) and is silently dropped by containerd, and an unknown name is silently dropped by containerd and rejected by CRI-O. | Write the canonical form (`SYS_RESOURCE`) |
| `EngineRuntimeProfileMutatedWhileReferenced` | The controller observed a spec change on a referenced profile: either a write the webhook did not block (the webhook is missing, misconfigured, or uninstalled), or a legal edit in a zero-reference window the controller never observed — the message names both, and when the webhook is healthy the second is the cause, so re-applying it changes nothing. Not evidence the edit was sanctioned. | Read the `Frozen` condition's message and check the webhook configuration before re-applying it from the release artifacts; either way, treat the changed content per [Profile Mutability](#profile-mutability): migrate references to a new profile |
| `EngineRuntimeLabelBackfillSkipped` | The profile controller did not patch a pre-existing object's `has-engine-runtimes` label because the mutating webhook would also normalize its stored spec, which could change the revision or roll workloads. The object stays unlabeled and admission keeps the unscoped lookup. | Touch or update the named object so the webhook can normalize its spec and stamp the label; do not force a label-only patch |
| `EngineRuntimeLabelBackfillFailed` | The profile controller could not patch the `has-engine-runtimes` label after repeated attempts. The object remains unlabeled, admission keeps the unscoped lookup, and the controller keeps retrying, 30 seconds after the warning and then twice as long after each further failure up to every 5 minutes, until the patch succeeds. A change to the object's spec triggers one attempt at once without restarting that schedule. | Inspect the event message and controller logs, fix the patch failure (for example webhook availability or validation), then let the controller retry |
| frozen-profile admission error | The ClusterEngineRuntimeProfile webhook rejected a spec update or delete of a referenced profile, naming the referencing objects. | Publish the revision as a new profile and migrate the references one at a time, or remove the reference first |

## Upgrading and rolling back

Upgrade with a single `helm upgrade`: the chart applies the CRDs ahead of the controller.
Write `component`, `targetContainers` and `containerPatches` only once the upgrade has completed,
because the previous controller ignores them. `helm rollback` keeps the new CRDs, so
remove those fields before rolling back past this release. The chart README's
[Upgrading section](../../deploy/helm/rbgs/README.md#upgrading) covers the procedure, and the full
controller×CRD behavior matrix is in the
[KEP's Upgrade / Downgrade Strategy](../../keps/531-engine-runtime-profile-injection/README.md).

## Use Cases

- **GPU Infrastructure**: Inject NVIDIA drivers, DCGM exporters, GPU utilities
- **Observability**: Add Prometheus exporters, logging agents, tracing sidecars
- **Security**: Inject security scanners, certificate managers
- **Common Dependencies**: Shared libraries across multiple inference deployments

## Examples

- [Engine Runtime Profile Example](../../examples/basic/engine-runtime/engine-runtime-profile.yaml)
- [Scoped delivery under customComponentsPattern](../../examples/basic/engine-runtime/engine-runtime-custom-components.yaml)
