# KEP-531: Engine Runtime Profile Injection

<!-- toc -->
- [KEP-531: Engine Runtime Profile Injection](#kep-531-engine-runtime-profile-injection)
  - [Summary](#summary)
  - [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
  - [Proposal](#proposal)
    - [Overview](#overview)
    - [User Stories](#user-stories)
    - [Design Overview](#design-overview)
  - [Design Details](#design-details)
    - [Effective Component Set](#effective-component-set)
    - [Scope Ownership](#scope-ownership)
    - [Per-Dimension Gates](#per-dimension-gates)
    - [Consent and Trust](#consent-and-trust)
    - [Duplicate Delivery](#duplicate-delivery)
    - [Role-Side Patches](#role-side-patches)
    - [Patch Grammar](#patch-grammar)
    - [Render Pipeline](#render-pipeline)
    - [Profile Mutability](#profile-mutability)
    - [Reference Tracking](#reference-tracking)
    - [Validation Model](#validation-model)
    - [Version Serving and Conversion](#version-serving-and-conversion)
  - [Compatibility Guarantees](#compatibility-guarantees)
  - [Risks and Mitigations](#risks-and-mitigations)
  - [Test Plan](#test-plan)
    - [Unit Tests](#unit-tests)
    - [Integration Tests](#integration-tests)
    - [E2E Tests](#e2e-tests)
    - [Upgrade / Downgrade Drills](#upgrade--downgrade-drills)
  - [Documentation](#documentation)
  - [Graduation Criteria](#graduation-criteria)
  - [Upgrade / Downgrade Strategy](#upgrade--downgrade-strategy)
  - [Feature Enablement and Rollback](#feature-enablement-and-rollback)
  - [Alternatives Considered](#alternatives-considered)
  - [Future Work](#future-work)
  - [Implementation History](#implementation-history)
<!-- /toc -->

## Summary

ClusterEngineRuntimeProfile (CERP) is the cluster-scoped object carrying
engine-runtime machinery, published independently of any workload. Its spec
declares `initContainers`, `containers` and `volumes` as full corev1 objects.
The render delivers each by append-if-missing, keyed by name; the role's
same-named declaration always wins, so a role can re-back a profile's mount
with its own PVC or Secret. A role references profiles through the
`engineRuntimes` list. The reference's legacy `containers` field appends env
and args into profile-declared containers; it is the imprecise grammar this
KEP supersedes. A profile referenced by any live role is immutable in spec; a
revision means creating a new profile and migrating references. The published
`updateStrategy` field was never consumed; immutability removes the surface
it would have governed. It and the never-consumed `injectContainers` are
deprecated here and removed at the next version boundary. Immutability is
enforced from the alpha (see Profile Mutability).

This KEP completes the selection on both sides. The profile side gains
`containerPatches`: RFC 6902 `add` operations with container-relative RFC 6901
paths, each firing at the containers the role consents to. The reference
side states, per `engineRuntimes` entry, where a referenced profile applies:

- `component` (optional) names the **one** component of the role's pattern
  the reference operates on: the workload's `leader`/`worker`, a declared
  component name, or, under standalonePattern, the role's own name. Absent,
  the reference keeps main's behavior and each pattern applies its default
  injection scope. Under standalonePattern it may stay absent even with
  `targetContainers` present, since the pattern has exactly one component.
- `targetContainers` (optional) organizes the surface **per container**: one
  entry per touched container, keyed by `name`. Listing a **role-declared**
  name is the **consent**: the profile's `containerPatches` fire there; the
  entry's `extraPatches` carry the **role's** own rules after the profile's.
  A **profile-declared** container entry receives only its `extraPatches`;
  the profile's rules target the consumer's engine containers, never its own.

The allowed patch paths cover four surfaces of a Linux process: filesystem
(volume mounts), environment, argv, and privileges (Linux capabilities). The
root allowlist is side-asymmetric. The profile side may address only the
shape-independent subset: env, volume mounts, and an outermost command wrap.
Argv surgery and capabilities are role-side-only roots, because only the role
author knows the container's command/args shape. The result is a generic
injection mechanism: rbg provides a capability set, and a plugin (an
acceleration package, a telemetry interposition library, a C++ hook package)
fits it by publishing a profile; rbg retains zero knowledge of the plugin's
internals. Same-name env entries resolve by position. The render applies every
patch verbatim, adding no winner rule; role rules land after profile rules,
so an appended role entry overrides and a head-inserted one defaults.

## Motivation

Engine-runtime concerns (an acceleration package, a telemetry sidecar, an
interposition library, a model-cache volume) are orthogonal to a workload's own
topology. Embedding them in every role spec makes every workload author copy
machinery they do not understand, and every publisher revision becomes a
fleet-wide edit. CERP extracts them into a cluster-scoped, independently
published object: the platform operator writes one profile; a RoleBasedGroup
author references it by name. The immediate driver is the plugin ecosystem
around the community inference engines. Publishers cannot write the workloads;
workload authors do not know plugin internals; the profile is the meeting point.

Four principles shaped CERP's design:

- **mechanism, not data**: a profile carries machinery and zero workload data;
  every divergent datum stays in the role;
- **one-way declarations**: only the role consumes the profile, never the
  reverse;
- **render-time, not admission-time**: stored objects stay as their authors
  wrote them; composition happens at render and fails before any pod is created;
- **cluster scope is a trust decision**: the publisher is trusted like a
  cluster admin of every consuming namespace; RBAC on CERP writes is the gate.

CERP's published surface answers half the problem; the other half was never
designed. The one customization grammar that exists is an imprecise full-object
merge. Issue [#531](https://github.com/sgl-project/rbg/issues/531) inventories
the defects this KEP answers:

1. **Pod-level injection is uncontrolled.** Referencing a profile injects
   wherever the pattern happens to; a role cannot say "this runtime belongs to
   the worker component."
2. **No way to touch role-declared containers.** A profile author cannot add an
   env var or a volumeMount to the role's own engine container.
3. **Role customization of profile containers is env/args-only**, expressed as
   full `corev1.Container` objects whose extra fields are silently ignored.
4. **The dormant `injectContainers []string`** predates any semantics; its shape
   cannot express the consent model this KEP needs.

## Goals

- A role can scope one `engineRuntimes` reference to a single pattern component;
  the absent-field default is byte-identical to main.
- RoleBasedGroupSet propagates the new fields to child RBGs with a directly
  written RBG's semantics; no second implementation.
- A profile can patch role-declared containers (env, volume mounts, an outermost
  command wrap) at listed targets via RFC 6902 `add` operations with
  container-relative RFC 6901 paths; argv surgery and Linux capabilities are
  role-side-only roots.
- A role can patch any container of the component, its own or the profile's, in
  the same rule format: one grammar for all role-authored modifications.
- The reference is a self-contained toggle: removal takes every modification it
  carried and leaves no residue in the role template.
- The legacy `containers` env/args merge keeps working unchanged, within the
  reference's component scope.
- Pre-existing objects render byte-for-byte identically to main.
- Validation is split: OpenAPI shape rules and the one CEL rule (the five-root
  path allowlist) apply at write time; the cross-field
  presence rule runs in the admission webhooks (its CEL form exceeds the
  apiserver's per-CRD cost budget); the webhooks also check the component
  vocabulary, and vocabularies and existence are re-checked at render time.

## Non-Goals

- A component opt-out of pod-level injection: deliberate non-injection stays
  inexpressible, as on main.
- Multi-component targeting per reference: one reference names at most one
  component; more components mean more references sharing the `profileName`.
- Attaching semantics to `injectContainers`: it stays optional and inert, as
  published, and is removed at the next API version boundary.
- Any rollout or orchestration machinery for profile revisions. Immutability
  settles how a profile change reaches existing workloads: it does not, while
  referenced. Versioning is the new-name-plus-reference-migration workflow
  defined in Profile Mutability; rbg provides nothing beyond it: no channels, no
  revision tracking, no automated migration.
- The deprecated workload surfaces: roles rendered as Deployment, StatefulSet or
  LWS. The new fields' semantics cover the RoleBasedGroup → RoleInstanceSet
  render path only. These surfaces take no new features: the follow-up
  implementation rejects the new fields there at write time via the shared
  role-side validation function riding the existing webhooks, the
  workload-type-annotation flip included; render failure backstops the
  webhook-absent window (Validation Model).
- `replace`/`remove`/`test` patch operations: the grammar is `add`-only.
- Mutating the injected pod-level content (initContainers, sidecars, volumes)
  via the patch grammar: patches address containers only.
- Any pod-spec mutation of role templates: resources, probes, ports, `hostIPC`,
  `terminationGracePeriodSeconds`, sysctls, `runtimeClassName` and kin stay with
  the role template author. (A `/dev/shm` enlargement remains expressible: an
  emptyDir `medium: Memory` volume plus a mount patch.)
- Tuning a profile-injected container beyond the four patch surfaces (its
  resources, `envFrom`, probes): the profile author sizes them; the consuming
  role's remedy is a republished profile, not a patch.
- Structural ordering guarantees, e.g. a profile's command wrap staying
  outermost whatever the role prepends. Role-side passes run after profile-side
  ones, so the role's `/command/0` insert lands outermost. A profile whose
  command wrap must be outermost relies on the role author not prepending into a
  listed container; a render-time warning event (`EngineRuntimeWrapShadowed`)
  fires when that happens. The reserved `replace` op and any ordering change are
  the future extension points.

## Proposal

### Overview

A ClusterEngineRuntimeProfile declares pod-level content (init containers,
sidecars and volumes) plus new per-container patch rules. A role's
`engineRuntimes` entry references a profile by `profileName` and, optionally,
narrows it to one `component`, organizing the container surface per container.
Each `targetContainers` entry consents to the profile's patch rules at that
container and holds the role's own patch rules for it:

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
spec:
  roles:
  - name: lg
    # ... other role fields omitted
    leaderWorkerPattern:
      template:
        spec:
          containers:
          - name: w
            image: w
    engineRuntimes:
    - profileName: vllm-runtime       # required; render-time resolution
      component: worker               # optional; absent = the pattern's default components
      targetContainers:               # optional; one entry per container this reference touches
      - name: w                       # role-declared; listing = consent to the profile's patches
        extraPatches:                 # the role's own patches for w; land after the profile's
        - jsonPatch: {op: add, path: /env/-, value: {name: TELEMETRY_ENDPOINT, value: 'sidecar:9090'}}
      - name: runtime-sidecar         # profile-declared; receives only its own extraPatches, not the profile's patches
        extraPatches:
        - jsonPatch: {op: add, path: /env/-, value: {name: FOO, value: bar}}
      containers:                     # legacy; unchanged
      - name: runtime-sidecar
        args: [--extra]
```

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: ClusterEngineRuntimeProfile
metadata: {name: vllm-runtime}
spec:
  containers:
  - name: runtime-sidecar
    image: vllm/runtime:latest
  volumes: [...]
  containerPatches:                   # profile-side: target-less rules, each firing at every listed role-declared targetContainers address
  - jsonPatch: {op: add, path: /env/-, value: {name: NCCL_DEBUG, value: INFO}}
```

The profile side uses the same rule format with different addressing:
`spec.containerPatches []ContainerPatch` entries are **target-less**: each is
`{jsonPatch}` and fires at every listed **role-declared** `targetContainers`
address of the referencing component. The split follows the knowledge: the
role author knows container names; a cluster-scoped publisher cannot.

```go
// ContainerPatch is one ordered patch entry, the format-selection
// wrapper shared by both sides. Today `jsonPatch` is the only format
// and is required; a future format joins as a sibling field,
// `jsonPatch` relaxes to optional and a oneOf rule takes over.
type ContainerPatch struct {
	// +kubebuilder:validation:Required
	JSONPatch *ContainerJSONPatch `json:"jsonPatch"`
}

// ContainerJSONPatch is a single RFC 6902 `add` operation applied to
// a container at render time; semantics are defined in Patch Grammar.
// `value` is schemaless at write time, unmarshalled strictly into
// the corev1 type the path implies at render; a mismatched shape is
// a render error attributed to the patch author. The path allowlist
// is enforced twice: the CEL rule below, and a render-time grammar
// re-check (segment boundaries, element-pointer shape) that a CEL
// string match cannot guarantee.
//
// +kubebuilder:validation:XValidation:rule="self.path.startsWith('/command/') || self.path.startsWith('/args/') || self.path.startsWith('/env/') || self.path.startsWith('/volumeMounts/') || self.path.startsWith('/securityContext/capabilities/add/')",message="path must be an element pointer under /command, /args, /env, /volumeMounts or /securityContext/capabilities/add"
type ContainerJSONPatch struct {
	// +kubebuilder:validation:Enum=add
	// +kubebuilder:validation:Required
	Op string `json:"op"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Required
	Path string `json:"path"`

	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Required
	Value runtime.RawExtension `json:"value"`
}
```

### User Stories

These stories cover the main shapes: a pod-level-only reference, wheel-delivered
plugins, a command wrap, an interposition library, layering, error and warning
paths, and multi-component delivery of one profile. Each uses the final grammar.

1. **A metrics sidecar for the leader, nothing else.** One sidecar scoped
   `component: leader`, no `targetContainers`: pod-level content injects into
   the leader only; the worker renders byte-identically; no `containerPatches`
   means no `UnaimedContainerPatch` warning.
2. **A pure-Python engine plugin, delivered as a wheel.** An image volume holds
   the wheel; an initContainer unpacks it into a shared emptyDir; the patches
   mount it read-only and add a `PYTHONPATH` env entry pointing at it via
   `/env/-`. The leader and worker references list the same engine container;
   the role's own data is one feature-gate env differing per component. The
   engine discovers the plugin through entry-point metadata; the profile never
   learns the engine's identity. The PATH-like name carries the grammar's
   image-ENV caveat: a same-named pod-spec entry replaces the image's ENV value
   wholesale, standard Kubernetes behavior no rule here can protect. The
   profile's value must be the complete path, the image's own entries included
   (Patch Grammar). Composable spellings: the wrapper convention and role-side
   composition.
3. **A runtime launcher wrapped around the engine command.** Wheel delivery as
   above, plus three reverse-order `/command/0` head inserts rendering `[python,
   -m, <launcher-module>, <original tail...>]`, and a role-side capability
   append. Argv surgery and capabilities are role-side roots; the grammar
   creates the intermediate path (no manual setup).
4. **A storage-transport interposition library with zero workload data in the
   profile.** An initContainer copies a preload library and its config into a
   shared volume; the patches mount it read-only, set `LD_PRELOAD`, and point a
   config-path env at the config. Every divergent datum (enable flag, endpoint,
   region, bucket) is role-owned via env entries in the reference's
   `targetContainers[].extraPatches`; credentials arrive via `secretKeyRef`,
   never plaintext. `LD_PRELOAD` carries the same image-ENV caveat as the wheel
   story's `PYTHONPATH` (Patch Grammar): a same-named pod-spec entry replaces
   the image's ENV value wholesale, so the value must be the complete list.
   Composable spellings: the wrapper convention or role-side composition.
5. **The full five-root bundle.** One profile exercising every root at once: the
   profile keeps the command head-insert, the env append and the volumeMount;
   the role owns the args head-insert and the capability append, the two
   role-side-only roots.
6. **The unscoped reference that warns.** A standalone role references the
   profile by `profileName` alone; the profile declares `containerPatches` (one
   env append), so pod-level content injects while the patches find no listed
   container. The render completes with an `UnaimedContainerPatch` warning: a
   soft signal, not an error.
7. **The render error that never reaches a pod.** A `targetContainers` entry
   naming `ghost` under `component: worker`: the render fails, no child workload
   is created, an `EngineRuntimeRenderFailed` event fires with the attributed
   error. The failure is render-vocabulary, kept out of the API's write path.
8. **Stacking two profiles on one container.** An accelerator and a telemetry
   publisher, both scoped to the worker and listing `engine`, in that order:
   the two `/env/0` head-inserts stack with the later-listed reference leftmost,
   so the rendered env is `[telemetry, accelerator, original]`; both volumes
   mount, and each profile's env entry is delivered under its distinct name.
9. **The same profile, delivered differently to two components.** One profile
   referenced twice: `component: leader` with no `targetContainers` (pod-level
   content only) and `component: worker` with an entry naming `engine`
   (pod-level content plus the env patch). The effective component sets are
   disjoint, the legal two-reference shape; the target-less leader reference
   emits the unaimed-patch warning.

### Design Overview

One reference is one scope: an `engineRuntimes` entry names a profile and,
optionally, the **one** component it covers. Absent, it covers the pattern's
default component set; main's behavior stays byte-for-byte, except
standalonePattern's single component, addressable without writing `component`.
The profile side gains `spec.containerPatches`: target-less rules, each firing
at every address the reference lists; consent and the role's own rules stay
per container, in `targetContainers` entries (Per-Dimension Gates states the
firing rules). Same-profile references own disjoint effective component sets,
except the exempt compatibility shape. The patch grammar is shared RFC 6902 `add`
element pointers under five roots, split asymmetrically by side: the profile
side may address only the shape-independent roots (`/env`, `/volumeMounts`,
`/command/0`). Render errors and warnings are events; write-time checks (CEL
shape, the webhook half of the invariants) are early feedback only.

A **render error** is a condition the render pipeline detects, failing the
whole render atomically: no child workload is created or updated, no partially
patched template is delivered, an `EngineRuntimeRenderFailed` warning event
fires on the role, and the error is attributed to the authoring object (role or
profile; the one author-less case is a missing profile, retried by the
reconcile). The severity is warning because nothing blocks a write: render time
is the deliberately chosen enforcement point. The outcome is still a failed
render, the opposite of the advisory warnings (`UnaimedContainerPatch`,
`EngineRuntimeNameCollision`, `EngineRuntimeEnvCollision`,
`EngineRuntimeWrapShadowed`, the capability form hazard), which never fail a
render.

## Design Details

### Effective Component Set

One reference names **at most one** component. A runtime covering several
components uses multiple references sharing the `profileName`: one reference, one
scope, so bare container names need no qualified `component/container` form.

| pattern | `component` absent | `component` present |
|---|---|---|
| leaderWorkerPattern | `{leader}` | `{component}` |
| customComponentsPattern | all declared components | `{component}` |
| standalonePattern | the single implicit component (the one pattern where `targetContainers` may appear with `component` omitted) | `{component}` (must equal the role's name, else render error) |

standalonePattern: "implicit component" is not "unnamed component". KEP-173
defines the pattern as **one component named after the role**, which main's
renderer implements (`constructRoleInstanceTemplateFromStandalonePattern` →
`WithName(role.Name)`). `component: <role name>` selects it; any other name
fails the render vocabulary check. The leaderWorkerPattern row records an
asymmetry in main's renderer: the worker template never receives pod-level
injection. This KEP preserves that default verbatim, so naming
`component: worker` is **new capability**, not a narrowing.

The absent column is main's default, decided per render path, i.e. which
templates carry the sidecar injector:

| render path | templates receiving pod-level injection |
|---|---|
| RoleInstanceSet, standalonePattern or customComponentsPattern | every component template |
| RoleInstanceSet or LWS, leaderWorkerPattern | the leader template only (the worker chain omits the sidecar injector) |
| legacy Deployment / StatefulSet (deprecated, see Non-Goals) | the single role template |

The legacy rows, and the LWS half of the leaderWorkerPattern row, record
existing behavior: those surfaces are deprecated (Non-Goals); every new
dimension is scoped to the RoleInstanceSet path; a deprecated-path render
keeps main's behavior verbatim for the references it can carry. The new fields
are rejected there, not given meaning: at write time via the shared validation
function, the annotation flip included (Validation Model); at render for the
objects the webhook-absent window admits.

RoleBasedGroupSet embeds the full `RoleBasedGroupSpec`; its controller
deep-copies `spec.groupTemplate.spec.roles` into each child RBG
(`deepCopyRoles` in `rolebasedgroupset_controller.go`). Children render through
the RoleInstanceSet path, so the new fields carry the same semantics by
propagation, with no second implementation: the role-side shared validation is
wired into the existing RoleBasedGroupSet webhook, and a test pins that a child
RBG carries `component`/`targetContainers` from the group template.

The absent-column expansion applies to pod-level injection (and the legacy
`containers` merge). `targetContainers` normally requires `component`; that is
the write-time webhook rule, with one exception: standalonePattern has exactly one
component, so a reference may list `targetContainers` with `component`
omitted, attaching to the role's own component. A written `component`
unequal to the role's name fails the same render vocabulary check as any
unknown component. Terminology: the user-facing word is **component**; the
internal resolver concept is `position`, used by the Render Pipeline section.

### Scope Ownership

Each reference expands to its effective component set (the table above);
ownership is enforced on that set: for one `profileName`, any two references
with intersecting effective sets are a render error. The set form covers the
mix: an unscoped reference implicitly covers the pattern's default set, so
under customComponentsPattern and standalonePattern it intersects every scoped
same-profile reference, while under leaderWorkerPattern only `component:
leader` overlaps, leaving `component: worker` the one legal mix. The exemption
is the **pure compatibility shape**: any number of references, all lacking
`component` (no `targetContainers`; `containers` allowed). It keeps main's
duplicate-reference semantics verbatim and is the only same-profile
combination old data can hold, so the rule is forward-compatible by
construction. Consequences: patch addresses cannot collide across same-profile
references, and every scoped consent and patch rule for a (profile, component)
pair lives in exactly one reference. Under standalonePattern an unscoped
reference with `targetContainers` is as scoped as `component: <role name>`
(same effective set, same ownership).

### Per-Dimension Gates

| dimension | direction | gate | absent means |
|---|---|---|---|
| pod-level injection | profile → pod | `component` (scope) | the pattern's default component set (main behavior) |
| container patches | profile → role-declared containers of the reference's component | `targetContainers` (the role-declared listed names) | patches fire nowhere; if the profile declares `containerPatches`, a warning event is emitted and the render succeeds. The same warning fires when the entries name only profile-declared containers, every consent address being absent. |
| role patches | role → any container of the component (role-declared or profile-declared) | the entry's `extraPatches` (presence) | nothing applies; no warning, because writing the rules is the consent |

A `targetContainers` entry names exactly one rendered container of the
reference's component, role-declared or profile-declared. Both kinds cover
init containers; the grammar distinguishes targets by name, not by kind. The
two kinds differ in what listing fires. The profile's `containerPatches` are
written for the consumer's engine containers and fire at role-declared entries
only; a profile-declared entry fires just its own `extraPatches`, so a
publisher's launcher wrap can never land around its own sidecar's command.
Consent is the role's to give over its own containers; the profile's containers
need no consent to themselves, and their entries stay addressable: the channel
that must survive the day `containerPatches` replaces the legacy `containers`
merge. Under standalonePattern the reference's component is the pattern's
single one, `component` written or omitted.

### Consent and Trust

Consent is per container, all-or-nothing across the profile's entire patch list:
listing `engine` also consents to its env additions, mounts, and command wrap.
Refusing one rule of a profile is the job of a separately published variant;
the reference cannot cherry-pick payloads. The grant, in one sentence: the
profile may add env entries and mounts to, and wrap the outermost command of,
the named containers. That is what the root split buys: no consented rule's
meaning depends on the consumer's command/args shape.

What consent does **not** gate: referencing a profile runs every
profile-authored container and mounts every profile volume. Those are full
corev1 objects, so a publisher controls the securityContext of its own injected
containers with no consent step. An argv prepend into a consented engine
container is code execution in that container's context: its image, service
account, and GPUs. `containerPatches` is a trust boundary for a fraction
of the surface; the profile reference itself is the real one. The trust premise
follows from the object scopes: CERP is cluster-scoped, its publisher
trusted like a cluster admin of every consuming namespace. Profile-side patch
values may carry `valueFrom.secretKeyRef` into the consuming namespace, a
consent-gated power. The converse, role content flowing into a profile-declared
container, is the role author's decision, not a blocked channel. Role-side
patches are no escalation path: the role author can already set any
securityContext on their own template containers. Alpha guidance: grant CERP
write verbs only to cluster-admin-equivalent principals.

### Duplicate Delivery

Referencing a profile twice can never inject duplicate containers, init
containers or volumes: a name already present, from the role's own template,
an earlier reference of the same profile, or a different profile, is never
appended twice. Append rather than merge is deliberate: merge needs ownership
rules for every field both sides might write, append needs only a name.
Volumes carry the same precedence: a role-declared volume with the profile's
volume name wins, so the profile's own volumeMounts read the role's volume,
the sanctioned re-backing of a profile's mounts with the role's own PVC or
Secret, a role-authored, reviewable decision. The delivery mechanics, stated
once:

| aspect | behavior |
|---|---|
| init containers | appended after the role's own (they run after them), append-if-missing by name |
| sidecars and volumes | appended, append-if-missing by name; the role's same-named declaration wins |
| the role's own containers | untouched by pod-level injection (no env, no volumeMounts from stages 1–2); profile `containerPatches` fire there only through a listed `targetContainers` entry; `injectContainers` stays inert |
| `RBG_*` env | reaches profile-injected sidecars, not profile init containers (the env injector scans `containers` only) |
| `rbg-cluster-config` mount | not mounted into profile sidecars: the config injector precedes the sidecar stage, and stateful roles only |
| missing profile | the render fails and the reconcile retries; no event on main, this KEP attributes it via `EngineRuntimeRenderFailed` |

One hazard is deliberate: when **two different profiles** declare the same
container or volume name, the earlier reference wins and the later profile's
same-named entry is skipped. Reordering `engineRuntimes` changes the winner,
so profile publishers should prefix names to avoid collisions. The skip is
deterministic but not silent: a render-time warning event
(`EngineRuntimeNameCollision`) fires on every cross-profile skip. The patch
dimensions handle duplicates per field: env entries by standard Kubernetes
last-occurrence semantics with a warning event (`EngineRuntimeEnvCollision`)
on every cross-source same-name creation, a volumeMount as an idempotent
no-op only under full-field semantic equality (a partial match is a render
error), and a duplicate Linux capability as an idempotent no-op (Patch
Grammar). The legacy `containers` env/args merge remains per-reference
additive, exactly as on main. Mixed same-profile references hit the
scope-ownership error above; the one legal mix renders byte-identically to
its all-scoped spelling.

### Role-Side Patches

The two sides are organized by **author**: the profile's
`spec.containerPatches` carries the publisher's rules (target-less entries,
firing at every listed address), while the role's rules live in the
`extraPatches` of its `targetContainers` entries. Each entry names its target
and consents to the profile's rules there. An entry name resolves against the
role-declared names snapshotted before injection plus the container names
this reference's own profile declares; anything else, a name injected only by
a different reference or profile, is a render error. A name the role's own
template also declares resolves to the role-owned container.

An entry name may be **role-declared**: the `extraPatches` are coupled to the
profile and disappear with the reference. Or it may be **profile-declared**,
configuring the publisher's code with env, args, command or mounts; its entry
fires only its own `extraPatches`, since the profile's rules never fire at
the profile's own containers (see Per-Dimension Gates). Profile-declared
targets include init containers. The legacy `containers` merge silently
no-ops for them: the override loop only ever scans the pod's `containers`
list. The patch grammar closes that gap, including the mounts main could
never deliver: a model-cache PVC or a log `emptyDir` is role-declared
content, and only the role-side patch holds both halves, the role-private
volume name and the profile's mount target. A patch's volumeMount names
resolve against the rendered pod's volume list with the same role-wins
precedence. Entries apply in list order, after the profile-side passes.
Same-name env resolution is positional (the two spellings, Patch Grammar).

### Patch Grammar

- Op: RFC 6902 `add` only. `replace`, `remove`, `test` are reserved for a future
  revision.
- Path: container-relative RFC 6901. The path space is an allowlist of exactly
  five roots, each addressed as a list element pointer, `<root>/<element>`,
  where `<element>` is `-` (append) or a numeric index (insert):

  | root | field | value |
  |---|---|---|
  | `/command` | `command` | string |
  | `/args` | `args` | string |
  | `/env` | `env` | corev1.EnvVar with a unique `name` |
  | `/volumeMounts` | `volumeMounts` | corev1.VolumeMount |
  | `/securityContext/capabilities/add` | `capabilities.add` | string |

**The root allowlist is side-asymmetric.** Profile-side entries may address
`/env`, `/volumeMounts`, and `/command/0` only; anything else is a render
error attributed to the profile. The rule follows the knowledge: an entry's
effect depends on its content (profile knowledge) and the target's shape
(role knowledge). `/env` and `/volumeMounts` are name-addressed and
shape-independent. Kubelet concatenates `command` and `args` into one argv,
and where the split falls is an authoring convention the publisher cannot
read. `/command/0` is a boundary operation on the concatenated argv,
identical under every convention **that sets a command**, and the profile
side's only argv vehicle: activation flags ride it as a wrap (the multi-entry
head insert, reverse order, whose `exec "$0" "$@"` re-splices the original
process). The wrap guarantees argv preservation, not engine-flag delivery.
The precondition is explicit. A target that sets neither `command` nor
`args` falls to the image ENTRYPOINT/CMD. An args-only target's argv starts
at the image ENTRYPOINT. Neither shape has an authored `command` for
`/command/0` to prepend to, and creating one is always a render error (the
entrypoint-merge rule above), on either side: the rule binds role-side
patches equally. No patch of either side can wrap such a target. The wrap
channels are exactly two. A role-declared args-only or bare target can be
wrapped by editing its template directly (the role author owns the shape).
A profile-declared args-only or bare target has no wrap channel at all: the
publisher ships a command-setting variant if a wrap is needed. A consumer whose
process is itself a shell script (`command: [sh, -c, "<script>"]`) is
opaque: `sh -c "<script>" --flag` makes the flag the inner shell's `$0`,
never reaching the engine. Engine flags for such consumers come from
role-authored patches or an explicit launcher contract, and the wrap's tests
assert the child process's actual arguments, not just the rendered command
array. `$(VAR)` expansion marks another hard boundary: it resolves pod-spec
entries only, so no render-time rule can reach the **image's** ENV. #531's
headline GPU-driver scenario, prepending to the CUDA image's
`LD_LIBRARY_PATH`, is served only by the wrapper convention: a structured
role-side head insert (`bash`, `-c`, `export
LD_LIBRARY_PATH=/opt/x:$LD_LIBRARY_PATH; exec "$0" "$@"`, reverse order)
whose shell expansion happens *inside* the container, after image ENV
applies. Role-side entries keep all five roots at any index: their author
wrote the shape, so argv surgery there is ordinary first-party authoring
risk. With profile-side `/args` out of the grammar, an argv token has
exactly one author, so the cross-side duplicate-flag question never arises.
Per-role divergent values cannot come from one static profile in any
design; they are role-side patches or published profile variants.

An index inserts at that position: `/command/0` prepends, so multi-element
head inserts are written in **reverse order**. `/env/0` head inserts also
interact with `$(VAR)` references, which resolve against earlier entries
only. An index past the list end or beyond machine integer range is a
render error, not a wraparound. Two deliberate deviations from strict
RFC 6902 accommodate the common nil-field container shape: a missing target
list is treated as empty where insertion is allowed, and intermediate
struct members along an allowlisted path are created when absent, except
`command` and `args`, whose creation can silently discard image-defined
process definitions. The exact rule follows the Kubernetes entrypoint merge
(containerd `WithProcessArgs`): when a container sets `command`, the image
ENTRYPOINT **and** CMD are already ignored, so creating `args` discards
nothing and is allowed; creating `args` is an error only when the container
sets neither `command` nor `args`, and creating `command` is always an
error. The emptiness predicate is `len == 0`, also correct for an
explicitly written empty array. Whole-list paths (`/env`) and member
addressing (`/env/name`) are rejected: `add` onto an existing location
replaces it, overwriting user values. The element segment must be `-` or
digits; no allowlisted token contains `~`, so RFC 6901 escape sequences
never pass.
- Values are raw JSON, schema-less by design: write time accepts arbitrary JSON
  for the value, and render time unmarshals it into the target field's corev1
  type, rejecting a mismatched shape with the error attributed to the patch
  author.
- Same-name env entries follow **standard Kubernetes semantics**; the render
  adds no winner rule. Every entry a patch creates lands verbatim at its
  stated position; the rendered list is never reordered or deduplicated.
  Kubelet resolves same-name entries by last occurrence; `$(VAR)` references
  expand against earlier entries only. The image's ENV sits below all of
  this: invisible to the render and to `$(VAR)` expansion alike, and
  replaced wholesale by any same-named pod-spec entry. That is standard
  Kubernetes behavior no rule here can protect. An author writing a name
  the image also sets (`PYTHONPATH`, `LD_PRELOAD`, the PATH-like family)
  must restate the complete value, the image's own entries included: the
  image's value can be neither referenced nor appended to from the pod
  spec. The join op (Future Work) is the render-time composition that
  would remove the hazard. Boundaries and one event qualify it:
  - **Within one patch list** (either side), two entries creating the same env
    name are an error: the earlier entry never takes effect, so a duplicate is
    always a mistake. The check needs the value unmarshalled, so at alpha the
    reference-side half rides the RoleBasedGroup webhook's shared check
    function, while the profile-side half fires at render with attribution (see
    Validation Model).
  - **Profile-side entries may only default.** A profile-side entry addressing
    a role-owned name is legal **only** at index `0`; a `-` append or an
    insert at any other index is a render error. The rule is itself
    positional: an insert whose index exceeds the role entry's own lands
    after it and wins by last occurrence, an override by position which the
    ownership boundary refuses. That index is unknowable to the patch
    author; an insert at or before it lands ahead of the role's entry and
    merely defaults. Only the head is statically knowable: an `/env/0`
    insert always precedes the role's entry and loses to it. The default is
    genuine across renders: effective while the role does not declare the
    name, superseded once it does. A name the target does not already carry,
    profile-authored vocabulary rather than role-owned, is addressable at
    any index.
  - **Role-side entries pick their effect by position.** The role side keeps
    every root at any index, and the render runs all role-side patches after
    every profile-side pass, so the two spellings are absolute. An appended
    entry (`/env/-`) lands after all profile content and wins its name: the
    **override** spelling, the same outcome the legacy `containers[].env`
    merge produces today by landing last. A head-inserted entry (`/env/0`)
    lands before all existing entries, loses to any same-named one, and is
    effective only when the name is otherwise absent: the **default**
    spelling, the role yielding to profile content. Two references'
    role-side entries creating the same name on one container resolve by
    reference order and spelling: appended entries land in reference order,
    so the later reference's entry wins; two `/env/0` head inserts invert
    it, the same head-insert geometry as the cross-profile rule below.
  - **`$(VAR)` consumers align by re-declaration.** A consumer positioned
    between two same-named entries keeps expanding against the earlier one:
    standard behavior, preserved even when the later entry wins the name. A
    role author aligning a consumer with a role-side override re-declares the
    consumer after the override, appending `Y=$(X)` after the appended `X`.
    The re-declaration lands last and becomes the consumer's final value;
    the add-only grammar needs no `remove` or `move` to compose this.
  - **Across profiles**, same-named entries are decided by position: values
    are never merged, resolution is silent in the list, prefixing names is
    the convention. Appends follow last-wins by reference order; `/env/0`
    defaults invert it, head-insert geometry putting the later reference's
    entry ahead so the earlier reference's default wins. Distinct names
    never collide: story 8's two profiles both head-insert and simply
    stack, the later reference's entry leftmost. Application order plus
    append-vs-head-insert picks the winner, the opposite direction of the
    container dimension, where append-if-missing lets the earlier reference
    win.
  - **The `RBG_` prefix is reserved.** An env name beginning `RBG_` belongs to
    the controller's own injection; a patch entry on either side creating one is
    a render error. This also protects names the controller does not inject yet.
  - **Cross-source collisions are visible.** Whenever a patch pass creates
    an env entry whose name already exists in the container's rendered list
    at that point, whether from the role template, another reference, or the
    other side, the render emits a warning event
    (`EngineRuntimeEnvCollision`) naming the container, the env name, both
    sources, the winning (later) entry, and the `$(VAR)` rule above. The
    outcome is the standard positional one and the render succeeds. The
    event exists because patch authors write without sight of the other
    side's content (the role author cannot see the cluster's profiles); it
    states what position decided. Alpha behavior, alongside
    `EngineRuntimeNameCollision`'s cross-profile skip signal; the legacy
    merge's duplicates (main behavior, unchanged) do not fire it.
  - **`envFrom` names are outside the positional rules, by design.** The
    ownership, default, and collision rules above read the container's
    direct `env` list only. A role that configures values through `envFrom`
    (a ConfigMap or Secret reference) contributes no names to that list.
    Kubernetes derives those names at container startup. A direct entry
    beats a same-named `envFrom` entry by **priority, not by position**; the
    order of entries in the pod spec is irrelevant across the two spellings.
    A profile-side env entry therefore wins any same-named `envFrom` value
    at any index. The collision event does not fire, because the name is
    absent from the rendered list, and no ownership rule protects it.
    The scope line is deliberate. The guarantee is user priority **within
    one spelling**: a profile-side default loses to a role-owned entry in
    the direct `env` list. Interactions across spellings (`env` vs
    `envFrom`, either vs image ENV) follow standard Kubernetes priority
    and are unprotected by any rule here. A role author who uses `envFrom`
    and needs a name to hold against profile content declares that name in
    direct `env`. The declaration makes it role-owned: a profile-side
    append onto it is a render error, and a head insert merely defaults.
    This is the same defensive spelling Kubernetes documents for
    overriding individual `envFrom` keys. Role-side entries need no such
    defense: they land last and win by position within the direct list,
    and the role author who wrote the `envFrom` is the same author choosing
    to override it.
- **volumeMounts.** A mount whose `(name, mountPath)` key matches an
  existing entry is an idempotent no-op only under **full semantic
  equality** of the unmarshalled structs; an absent field and an explicit
  zero value count as equal. A partial match, key equal and any other field
  different, is a render error, since `add` cannot modify the existing
  entry. The same volume `name` at a different `mountPath` is a legal
  second mount. A `mountPath` already used by a different volume name is a
  render error: the apiserver rejects duplicate mount paths within a
  container at pod admission, so rendering one would fail at pod creation
  anyway, a shadowing the merge refuses to create. A mount whose `name`
  resolves against no volume in the final rendered pod's volume list (after
  the same-name role-wins precedence) is likewise a render error, attributed
  to the patch author. The apiserver would reject the pod at admission, and
  a deferred failure would violate the render's atomic guarantee. Two
  entries in one patch list creating the same key are an error.
- **Capabilities.** A capability already present is an idempotent no-op, by
  verbatim match. Names pass through **verbatim, no normalization**: the
  capability set drifts across kernel versions, so a render-time list check
  would falsely reject names newer kernels accept. The unknown-name policy
  is the runtime's, exactly as for corev1 pod specs: containerd matches
  case-insensitively but silently drops `CAP_`-prefixed and unknown names;
  CRI-O fails creation on unknown names (kubernetes#119569). One form
  hazard gets a render-time signal: a name not matching the canonical
  uppercase form `^[A-Z]+(_[A-Z]+)*$`, or matching it while carrying the
  `CAP_` prefix (checked case-insensitively: the prefixed form passes the
  uppercase check, `CAP_SYS_ADMIN` being all-caps, yet is exactly the one
  containerd silently drops), emits a warning event attributed to the role.
  Not an error: lowercase works on both runtimes, the prefixed form only on
  CRI-O. Well-formed unknown names pass silently; PodSecurity admission
  gates additions when the rendered pod is created.
- Override is positional, not refused; what no `add`, positional or not, can
  do is **join** values (the patch value is static JSON, written without
  sight of the target). The reserved `replace` op and a future join op cover
  it (Future Work).

### Render Pipeline

Stages 1 and 2 are **interleaved per reference**, main's `sidecar_builder.go`
pass, unchanged. The two patch passes are phased by **author, not by
reference**, both following `engineRuntimes` list order.

1. Pod-level injection (initContainers, sidecars, volumes, append-if-missing,
   per reference).
2. Legacy `containers` env/args merge, per reference, immediately after that
   reference's stage-1 append, within the reference's effective scope.
3. Profile-side `containerPatches` at the listed role-declared
   `targetContainers` addresses (the profile-side roots only), for **every
   reference covering the component, in list order**, each pass applying that
   profile's own patch list in order.
4. Role-side `extraPatches`, in the same reference order, each pass applying its
   own list in order into the entry's container, all five roots at any index.

Interleaving the patch passes per reference would let a later reference's
profile-side append land after an earlier reference's role-side append and win
its name by position, defeating the role author's append-to-override spelling.
The author-phased boundary closes exactly that: stage 4 runs only after every
stage-3 pass, so a role-side `/env/-` lands after all profile content and wins
its name however many references follow the author's own. Reordering shifts
both phases together; list order decides only within a phase. Positional
overlaps inside stage 3, same-name entries from different references' profile
passes, land at their stated positions under kubelet's last-occurrence rule
and emit the `EngineRuntimeEnvCollision` warning event (Patch Grammar).
Stages 1–2 complete for every reference before any stage-3 pass, and the
passes apply in list order to the same template, so each pass sees every
reference's pod-level content plus the output of earlier passes. That geometry
stacks story 8's head inserts and is why the volumeMount rules catch
collisions between different references' patches as each pass lands.

No pass treats as role-owned an env name created only by another reference's
patches. Role-owned names come from two static sources, so check timing cannot
change the outcome: the role template's own env entries, read off the
containers named in the pre-injection snapshot (the snapshot holds container
names; the env names come from those containers' templates), and the role's
own legacy `engineRuntimes[].containers[].env` names. Legacy-merge output is
role content, so a profile append onto such a name is the same render error
the Patch Grammar promises for role-owned names.

Role-side targets may overlap profile-side ones, so the fixed order carries
semantics: a role-side `/command/0` insert is the rendered command's index 0,
and among profile-side `/command/0` inserts the later reference's wrap lands
outermost by head-insert geometry. The outermost-premise cost and its
render-time event (`EngineRuntimeWrapShadowed`) are recorded in Non-Goals. Env
overlaps are never adjudicated: the entries land verbatim, standard kubelet
last-occurrence semantics decide, and the `EngineRuntimeEnvCollision` warning
event fires on every cross-source same-name creation.

One further main behavior is preserved verbatim because the compatibility path
depends on it: a legacy override naming a container the reference's own profile
does not declare is skipped silently, with a V(1) log line, including when a
later reference would inject it; and an override naming an init container is
always a silent no-op (the override loop scans only the pod's `containers`
list).

The engine-runtime stages sit inside the role's full injector chain, and their
position is load-bearing: the patch passes run **after** the built-in chain,
leaving the patch grammar the only writer. The `RBG_*` variables are the
controller's own injection, a third ownership class that is neither role nor
profile content. Hence the reserved `RBG_` env prefix (Patch Grammar) and the
same reservation on the controller-injected `rbg-cluster-config` volume
(stateful roles' discovery ConfigMap mount): a patch entry adding a volumeMount
naming it is a render error, so neither author can steer role code at the
controller's own config surface.

Main's pod renderer already ran a chain per component template: template
resolution (inline `template` or `templateRef`; templateRef is prohibited for
LWS workloads), strategic-merge patches and the built-in injector passes
(config, sidecar stages 1–2, env, LWP env; two to four passes by chain: the
worker chains omit the sidecar injector and the LWP env injector runs on the
RoleInstanceSet chains only), followed by exclusive-topology affinities,
gang-scheduling fields and the applied labels/annotations. This KEP keeps that
chain unchanged and adds its extension points to it:

```mermaid
flowchart TB
    R["resolve / plan (new), once per role:<br/>fetch profiles · expand scopes ·<br/>ownership check · unaimed warning"]
    T["role template: inline or templateRef"]
    M["leader/worker templatePatch (LWP only)"]
    G["position gate (new, RoleInstanceSet path only): the component must be<br/>in the pattern's vocabulary, else render error"]
    S["name snapshot (new): the role-declared container<br/>and init-container names, recorded before any injection"]
    B["built-in injectors (main):<br/>config · sidecar stages 1–2 (component-scoped) ·<br/>env · LWP env"]
    P["patch passes (new): stage 3 profile-side rules,<br/>then stage 4 role-side rules, in list order"]
    X["topology · gang scheduling · labels"]
    T --> M --> G --> S --> B --> P --> X
    R -. "EngineRuntimePlan" .-> G
```

`InjectSidecar` runs only where a reference's effective component set contains
the rendered component, so a worker template under leaderWorkerPattern skips
stages 1–2 entirely unless a reference names `component: worker`.

- **Resolve/plan (once per role, new).** `ResolveEngineRuntimes` fetches the
  referenced profiles, validates each reference's `component` against the
  pattern's vocabulary (an unknown name fails the render here; under
  leaderWorkerPattern or customComponentsPattern it would otherwise create an
  unused plan key and silently inject nothing), expands each reference to its
  effective component set, enforces scope ownership, and emits the
  unaimed-patch warning. The warning fires per reference whenever a profile
  declaring `containerPatches` is covered by the reference with no
  role-declared consent address: either no `targetContainers` at all, or
  entries naming only profile-declared containers (Per-Dimension Gates). Its
  output, the `EngineRuntimePlan` keyed by component, is consumed by every
  rendered template; no profile is fetched or re-validated per template.
- **Per rendered template (new gating, retained core).** The position gate, a
  RoleInstanceSet-path gate only (the deprecated LWS and Deployment/StatefulSet
  renders keep main's behavior verbatim for the references they carry), fails
  the render if the template's component is not in the role pattern's
  vocabulary; a pattern/workload-type mismatch would otherwise silently drop
  the engine runtime content. The role-declared container **and init-container**
  names are snapshotted after template resolution and merge patches, forming
  the ownership boundary for both passes: a `targetContainers` entry naming a
  role-declared name resolves to the role-owned container regardless of
  same-named profile declarations, and an entry naming a profile-declared
  container is resolvable only once that container's own injection (stages
  1–2) has landed. The built-in injector chain then runs, the sidecar stage
  running main's logic scoped to the reference's effective components,
  followed by the patch passes. Any stage error fails the whole render with a
  warning event (`EngineRuntimeRenderFailed`); no partially patched template
  is delivered.

### Profile Mutability

A profile is immutable while referenced. The moment any live RoleBasedGroup,
or any RoleBasedGroupSet whose spec embeds the full reference list, carries an
`engineRuntimes` entry naming the profile, its `spec` is frozen. Labels and
annotations stay editable for operational use.

**Create is unrestricted.** The webhook intercepts UPDATE and DELETE only. A
brand-new profile has no references by construction.

Two alternatives were considered and rejected:

- **Intercept CREATE while a dangling reference to the same name exists.**
  This would close the same-name-recreate sub-case of the second
  interleaving below. It would also reject the legitimate recovery order: a
  referencing workload applied before the profile it names, the common
  GitOps workload-then-profile sequence. In that state the only object the
  user could edit to unblock the CREATE is the reference itself, so the
  remedy would be to delete the reference. That punishes a valid adoption
  path to close a sub-case that requires a DELETE and a reference creation
  to land inside the same uncached-lookup window.
- **Bind references to a UID or a generation instead of the name.** This
  changes the published `profileName`-only reference shape, breaking the
  byte-for-byte guarantee (Compatibility #1): existing references carry no
  UID. It also breaks the revision workflow's own rollback, which restores a
  reference by name to a re-created old profile (the UID differs).

The dangling-reference outcome of the same-name-recreate sub-case is accepted
and named below.

**Delete is closed by the same admission check.** The webhook intercepts
DELETE and rejects it while a live reference exists. Outside the accepted
interleavings, this closes the delete + recreate-under-same-name bypass at
its first write. Inside the second interleaving's window, the recreate lands
on a dangling reference; that outcome is named below.

There is deliberately no
in-use finalizer beside the webhook. With `failurePolicy: Fail` registration
(below), a down or unreachable webhook fails the write closed, so a finalizer
would duplicate the admission check's coverage. When the webhook configuration
is uninstalled or rolled back the freeze is off entirely and spec edits pass
unimpeded; a finalizer holding deletes alone would enforce one facet of an
abandoned policy, inconsistently, and strand deletion until manual cleanup.
The PVC-protection analogy fails on the outcome as well: a profile deleted
under a dangling reference is a visible, recoverable render failure (the
same-name recreate window below aside), not irreversible data loss. The
freeze lifts when the last reference is removed:
the profile returns to its pre-adoption freely editable, deletable state, so a
drained profile can be revised in place and re-adopted.

A publisher who needs to change a referenced profile publishes the revision
as a **new profile**, `vllm-runtime-v2` beside `vllm-runtime`; consuming roles
migrate their references one at a time, each migration the role author's
explicit re-consent to the new content. Nothing orchestrates the migration:
the old profile keeps serving unmigrated roles, both versions run side by side
as long as the fleet is heterogeneous, and the old profile becomes editable or
deletable again once its last reference leaves. Keeping the old profile around
is also its own rollback: restoring a reference to it is a role-side edit,
subject to the same review as any other.

Enforcement is a CERP validating webhook: on update it compares `old.spec` to
`new.spec` and rejects a substantive change while a live reference exists. It
consults references across RoleBasedGroups and RoleBasedGroupSets
via an **uncached lookup**, scoped to the objects carrying the reserved
`rbg.workloads.x-k8s.io/has-engine-runtimes` label. For a referenced
profile, the label bounds the response to objects labeled as using any
engine runtime profile (the webhook picks out the entries naming the profile
itself), not the work kube-apiserver does to find them: it still matches the
selector against every RoleBasedGroup and RoleBasedGroupSet. Where
kube-apiserver serves consistent Lists from its watch cache
(`ConsistentListFromCache`, on by default from Kubernetes 1.31, with etcd
3.4.31+ or 3.5.13+), that is an in-memory scan of every cached object;
otherwise, as by default on 1.28–1.30, it reads every object from etcd and
filters by label afterwards. Profile writes are rare
platform operations, and skipping the informer cache removes the stale-cache
variant of the window below. The RoleBasedGroup and
RoleBasedGroupSet admission defaulters maintain the label on every write; v1alpha1
writes reach the same webhook through Equivalent matchPolicy. The label is
derived from the roles' `engineRuntimes`, and the profile controller backfills
it onto referencing objects written before the label existed. Until
that backfill converges after an upgrade or restart, the webhook falls back
to the unscoped lookup, so pre-label references still block writes; once a
clean scan converges, the scoped lookup takes over, and a zero-result scoped
lookup is confirmed with the unscoped live lookup before a profile write is
admitted, so a write to an unreferenced profile pays the unscoped lookup's
cluster-wide cost on top of the scoped lookup's own scan. Each lookup lists
RoleBasedGroups and RoleBasedGroupSets separately, so that write makes four
LIST requests; where they are read from etcd, that is twice the reads of the
unscoped lookup alone. Objects written with the
webhooks disabled (`--enable-webhooks=none`, a debugging mode) can drift from
the label; that mode has no admission to protect anyway. With leader election
enabled, non-leader replicas serve webhooks but never run the controller.
Each replica still runs its own read-only startup scan through the manager's
cache and flips its local convergence gate once it observes a clean label
state, so every webhook replica eventually takes the scoped lookup. A set's
group template counts as a reference even
at zero replicas, no child RBG required. The rejection names the referencing
objects and points to the new-profile workflow. The webhook deploys with the
controller image, mirroring the RoleBasedGroup webhook's deployment shape, and
is registered `failurePolicy: Fail` from the alpha, matching that webhook.
Rejection from the first release, with no warning window, rests on the API
stage rather than on a field survey: both served
ClusterEngineRuntimeProfile versions are alpha, where the Kubernetes API
conventions permit breaking changes without staging, and the profile feature
has no known adoption, so no existing reference's editability is expected to
change on upgrade; a cluster that does reference a profile meets the same
remedies as any other: remove the reference first, or roll back the webhook
entry, both documented below.

Three interleavings of this window are accepted; each needs a rare pair
(a profile write and a reference creation in flight at once) to coincide
inside the uncached lookup's window. First, a role creation genuinely in
flight while a profile update passes the check: the update was admitted
against a reference-less profile, and the role's first render reads the
post-update content: a successful render, indistinguishable from a profile
edited before it was ever referenced. Second, the same window against a
profile DELETE: the deletion is admitted against a reference-less cluster
before the referencing role is stored, the profile object goes away, and
the dangling reference fails its next render exactly as a missing profile
does (`EngineRuntimeRenderFailed`), unless a profile is recreated under the
same name first: the dangling reference then resolves against the recreated
object and the role silently consumes its content, with no render failure (the
profile exists) and no drift signal (a CREATE is not a spec change on a
referenced profile, and the tracking state rebaselines at the current
generation). Third, riding the update window: the referencing role is stored
and rendered before the update commits, so its later re-renders consume the
changed content on a live reference: silent content drift, the accepted
residual of the window, with the controller's CERP watch warning event as the
only signal. The controller backstops a missing, misconfigured, or uninstalled
webhook: it watches CERPs (the watch the reference tracking below rides
on), and a spec change observed on a referenced profile emits a warning
event on that profile. The signal fires on the spec-change paths the webhook
did not block, evidence of the webhook's absence rather than silence; the
same-name recreate above (a CREATE, not a spec change) is the watch's one
blind spot among them.

`updateStrategy` is deprecated in both served versions: it was accepted and
never consumed, and immutability removes the surface it would have governed;
there is no *when does a change reach existing workloads* question left to
own. Its `Deprecated:` doc-comment marker renders into the OpenAPI
**description**. controller-gen does not emit the schema-level
`deprecated: true` flag from field comments; setting that flag would take a
CRD post-processing step and is out of scope here. The field stays accepted
for stored objects and is removed at the next version boundary alongside
`injectContainers`. The render-time contract is unchanged: every
role render still reads the live profile once (`ResolveEngineRuntimes`) and
merges by the rules above; immutability does not snapshot content anywhere, it
guarantees the live object cannot drift out from under a referencing workload.

### Reference Tracking

The controller maintains the reference state in CERP status, publishing what
its CERP watch already computes, as display and detection surface.
Rendering never consults it: the render reads `spec` exactly as before, and
enforcement stays with the webhook; status is never authoritative.

- `status.referenceCount`: the count of live references (RoleBasedGroups and
  RoleBasedGroupSet group templates), surfaced as a `REFERENCES` printer
  column so an operator sees the freeze in `kubectl get` before attempting
  an edit or a delete: the human-factor guard on the paths admission guards
  mechanically.
- `status.referencedGeneration`: the `metadata.generation` at which the
  profile became referenced, recorded on the none-to-referenced transition and
  cleared when the last reference leaves. The field names the fact, not the
  policy: the freeze derives from being referenced, and a baseline recorded at
  the reference event stays truthful under any future immutability semantics.
  `metadata.generation` increments only on spec changes (labels and
  annotations never bump it), so a recorded baseline that no longer matches
  the live generation is evidence the spec changed since the baseline was
  recorded: a bypassed write, or a legal edit in a zero-reference window the
  controller never observed. The controller emits a warning event
  on that profile and moves the condition below to its drifted reason; the
  baseline is not refreshed while referenced, so the drift stays visible until
  the reference set drains. When the last reference leaves the baseline
  clears, and a profile re-referenced later records afresh: a bypassed edit
  made during the drained window leaves no residual status evidence, only the
  events already emitted.
- a `Frozen` condition: `True` while referenced (reason `Referenced`),
  flipping to reason `SpecChangedWhileReferenced` when `metadata.generation`
  no longer matches `referencedGeneration`. The condition carries the policy
  state (whether the profile can be edited), while the fields carry the
  facts it derives from.

The controller writes status only on change, avoiding churn on unrelated
reconciles. The fields mirror into the v1alpha1 status schema, and the
controller already holds update RBAC on
`clusterengineruntimeprofiles/status`. Persisting the baseline is what the
watch alone cannot do: drift detection survives controller restarts, where a
watch-event-only backstop forgets. A backup tool that skips `status` resets
the baseline only; the count and condition rebuild on the next reconcile,
and enforcement was never status's to begin with.

### Validation Model

Write-time shape validation is OpenAPI-native — the DNS-label patterns on
container names, list bounds, the `op` enum — plus one CEL rule, the five-root
path allowlist (shared
rule text and messages on both the CERP and the reference side). The
cross-field presence rule — `targetContainers` requires `component`, except
under `standalonePattern` — is enforced by the admission webhooks
(`ValidateEngineRuntimes`, run by the RoleBasedGroup and RoleBasedGroupSet
validators and re-run by the render-time resolver as the authoritative
backstop), not by CEL. The CEL form of the rule is a comprehension over the
uncapped `engineRuntimes` list scoped at the uncapped `roles[]`, and the
apiserver's CEL cost estimate rejects the CRD carrying it by more than 100x
the per-CRD budget. The envtest spec "KEP-531 presence rule placement"
(test/envtest/testcase/rbg/engine_runtime_celcost_test.go) pins this as an
executable invariant against the suite's kube-apiserver: a server-side
dry-run create of the generated CRDs stamped with the rule below is
rejected, while the unmodified CRDs are admitted, so the rejection is
attributable to the rule alone. The rule as
originally sketched was:

```go
// +kubebuilder:validation:XValidation:rule="!has(self.engineRuntimes) || self.engineRuntimes.all(p, !has(p.targetContainers) || has(p.component) || has(self.standalonePattern))",message="targetContainers requires component to be set, except under standalonePattern"
type RoleSpec struct { /* fields as published */ }
```

If the apiserver's cost model ever admits the rule, the pin fails loudly and
the placement can be revisited. The webhook form needs no version-specific
v1alpha1 predicate: the shared validation runs on the converted Hub object,
so the standalone exemption reads `standalonePattern` directly, and the
v1alpha1 empty-`components` edge is handled by the conversion's pattern
inference rather than re-encoded in rule text. The entry-level
`extraPatches` are structurally nested inside their `targetContainers`
entry (gating the list gates them), and `targetContainers` is
`+listType=map` keyed by `name`, so duplicate names are rejected by the
apiserver for free.

The reference-side Go shape: `EngineRuntime` keeps `profileName` and the
legacy `containers` and inert `injectContainers` exactly as published
(`profileName` is required in the published schemas, with no `minLength`),
and gains `component` (`+optional`, `MinLength=1`, no pattern) and
`TargetContainers []EngineRuntimeTargetContainer` (`+optional`, `MinItems=1`,
`MaxItems=32`, `+listType=map`, `+listMapKey=name`). An entry carries `name`
(`Required`, `MaxLength=63`, the DNS-label pattern
`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`) and `ExtraPatches []ContainerPatch`
(`+optional`, `MinItems=1`, `MaxItems=32`, `+listType=atomic`).

`MaxItems=32` applies only to the new lists. Those are
`targetContainers` per reference, `extraPatches` per `targetContainers` entry,
and `spec.containerPatches` per profile. They are new fields, so no
compatibility surface is touched. The cap also bounds the patch volume a
single reference can carry (`extraPatches` values are schema-less), one of the
few size controls short of the apiserver request limit. The published lists
(`roles`, `engineRuntimes`) carry **no new caps**: capping them inside the
already-published v1alpha2 would reject stored objects on any update. If the
CEL cost budget is exceeded, the remedy is restructuring the check out of CEL —
into OpenAPI-native validation, or where no native rule can express it, into
the admission webhooks (the presence rule above is the demonstrated case) —
verified against the oldest supported kube-apiserver (1.28) via envtest. Patch
values are expected small; a per-value size CEL rule is a beta candidate, and
until then object size is bounded only by the apiserver request limit.

The lack of a pattern on `component` is deliberate: its source fields
(`RoleSpec.Name`, `InstanceComponent.Name`) accept any non-empty string, and a
standalone role named `MyRole` renders today, so `component: MyRole` must write.
Existence is settled at the plan-time vocabulary check. Container-name
fields keep their DNS-label patterns, matching Kubernetes core.

The intra-object invariants split by authorship. The role-side four
(same-profile effective-set overlap; a `component` outside the pattern's
vocabulary, standalone's must-equal-the-role's-name the special case;
duplicate env-name creation within one entry's `extraPatches` list; and the
new fields present on a role whose workload type routes through a deprecated
surface, Deployment/StatefulSet/LWS) are profile-independent, so they ride the
**existing** validating webhooks as one shared validation function at three
call sites: the RoleBasedGroup and RoleBasedGroupSet webhooks (the embedded
`RoleBasedGroupSpec` is writable there too) report them at write time as
synchronous, attributed errors, and the resolver re-runs the same function on
every pass as the authoritative gate. The workload-type check needs the
resolver leg, but for the webhook-absent window, not for the annotation
flip. The workload type is a mutable annotation
(`rbg.workloads.x-k8s.io/role-workload-type`, default RoleInstanceSet), and
both webhooks intercept CREATE and UPDATE, checking the whole object on each
(the existing pattern the shared function rides), so flipping a written role
to a deprecated surface is itself a rejected spec update. The leg is
load-bearing because an uninstalled webhook
configuration validates nothing, and objects written during an old-controller
window reach the new renderer by reconcile, not by admission, and the render
fails there with `EngineRuntimeRenderFailed`, the loud outcome, rather than
silently dropping the fields.

The profile-side half splits. The immutability rule has a write-time home, the
CERP webhook above, and the earlier rejection of admission-time profile reads
does not transfer to it: an RBG webhook consulting a profile answers a
**content** question with two change sources (the profile can be created or
edited after the Role, so the answer is stale by construction), whereas a CERP
update consulting live references answers a **policy** question with a single
change source, reference create/delete, and the residual interleaving (a role
admitted just after the update passed) leaves that role reading content no
older than what its author could already have seen. The content checks keep
no write-time home: the CERP's CEL can express the root rules but not the
unmarshalling the
env-duplicate check needs, so duplicate env-name creation within the profile's
own lists and a profile-side entry addressing a role-side-only root stay at
render, and tightening the CERP copy of the path allowlist to the profile-side
three roots is the beta candidate. Existence, the target containers and their
ownership class, and the value shapes stay at render by necessity. Render
remains the sole authoritative gate for content; the webhooks are early feedback
for what each object can answer about itself.

### Version Serving and Conversion

CERP runs per-version schemas with a `None` conversion strategy, and v1alpha1
CERP is still served, so `spec.containerPatches` is mirrored into the v1alpha1
schema with identical shape. The mirror is load-bearing: `None` conversion
preserves nothing, so without it a write through v1alpha1 would prune the field
against that version's schema, and a v1alpha1 typed client's read-modify-write
would erase it; with identical shapes the `None` conversion stays
trivially lossless. RBG converts through hand-written Hub functions
(`ConvertTo`/`ConvertFrom`), so the reference-side fields (`component`,
`targetContainers` with each entry's `extraPatches`) mirror into v1alpha1
through the `convertEngineRuntimes` helpers in both directions, alongside the
pre-existing `injectContainers` and `containers`. The write-time surface is
thereby symmetric: the entry-name DNS-label rule and the five-root path
allowlist (the shared patch type) are generated into both schemas, while the
presence rule needs no per-version form at all — the webhook validates the
converted Hub object, so one Go function serves both versions — and
round-trip losslessness through both Hub conversions, plus the CERP v1alpha2 →
v1alpha1 update → v1alpha2 round trip keeping `containerPatches` and the
tracking status fields (`referenceCount`, `referencedGeneration`, the
`Frozen` condition), is pinned by envtest.

## Compatibility Guarantees

The four write-time scenarios for (`component`, `targetContainers`):

| # | `component` | `targetContainers` | behavior | guarantee |
|---|---|---|---|---|
| 1 | absent | absent | injection and legacy merge across the pattern's default components; no patches; warning event iff the profile declares `containerPatches` | **rendered output byte-for-byte identical to main**; the warning event is the only possible delta, and a pre-KEP profile cannot trigger it (item 1 below) |
| 2 | set | absent | injection and legacy merge to the named component only; no patches; warning event iff the profile declares `containerPatches` | new capability: scope narrowing for components main's default reaches, scope extension for those it does not (`worker` under leaderWorkerPattern) |
| 3 | set | present | injection to the named component; the profile's `containerPatches` fire at every listed role-declared entry, and each entry's `extraPatches` land after them (a profile-declared entry fires only its own) | new capability: the full precise-targeting path |
| 4 | absent | present | under standalonePattern: attaches to the pattern's single component (the webhook exemption); under the other patterns: the admission webhook rejects at write time | new capability under standalonePattern; impossible state elsewhere, never reaches render |

1. **Pre-existing references are byte-for-byte stable.** References that set
   only `profileName` render identically to main; a pre-KEP profile has no
   `containerPatches`, so no warning can fire on upgrade.
2. **Profile evolution is safe, structurally.** A referenced profile cannot
   change. A publisher wanting `containerPatches` in the delivery publishes
   a new profile; pre-existing references keep rendering the frozen original
   while they keep their reference. Admission rejection enforces this
   fail-closed from the alpha. A reference added to a profile already
   declaring `containerPatches` gets the patches only through listed consent,
   one warning event per consent-less reference.
3. **The legacy `containers` mechanism is untouched.** Same merge, same call
   sites; its comments gain a supersession note. The legacy merge follows the
   reference's scope. Coexistence order: legacy merge first, profile patches
   after, role patches last. The legacy override (role wins, last-wins) keeps
   its exact outcome; legacy-only duplicates never error.
4. **The dormant `injectContainers` field stays exactly as published.** Optional
   and inert in both schemas; removed at the next API version boundary. No user
   can lose behavior they had: the field never functioned.
5. **No published name is renamed.** `profileName` and `containers` keep their
   JSON keys. The four new JSON keys (`component`,
   `targetContainers`, `targetContainers[].extraPatches`, and the profile
   side's `spec.containerPatches`) are new keys.
6. **The CERP lifecycle change binds an alpha surface with no known adoption.**
   The spec freeze binds referenced profiles from the moment the new
   controller runs; both served versions are alpha, where the Kubernetes API
   conventions permit breaking changes without staging, and the profile
   feature has no known adoption, so no pre-existing referenced profile is
   expected to change state on upgrade. Should one exist, the remedies are
   the revision workflow's own: deletion, now rejected by
   admission while referenced, requires removing the reference first
   (exactly the remedy the revision workflow prescribes), or rolling back
   the webhook entry. `updateStrategy`, deprecated
   by the revision workflow, is still accepted throughout.

## Risks and Mitigations

The adversary model: a compromised or malicious profile publisher, a compromised
registry image, or a compromised RBG author. The powers a profile reference
grants, and their mitigations:

| risk | mitigation |
|---|---|
| Referencing a profile runs publisher-authored containers and volumes with **no consent step**, including `privileged: true` securityContext and hostPath volumes on the profile's own containers (node-level blast radius). | CERP write RBAC restricted to cluster-admin-equivalent principals; PodSecurity admission in consuming namespaces is a backstop: a profile whose containers violate it fails at pod admission, not render. |
| A compromised registry image substituting what a profile-declared container runs. | No in-API mitigation: image integrity (image signing, admission policy) is cluster infrastructure outside this KEP; a hand-written pod spec referencing the same image carries the identical exposure, and this KEP neither widens nor gates it. |
| An argv prepend into a listed engine container is code execution in that container's context (its image, service account, GPUs). | A `targetContainers` entry is an explicit, per-container, reviewable consent line in the role's spec; consent granularity beyond per-container is the profile variant (future work). |
| Secret channel: profile-side patch values read consuming-namespace Secrets via `valueFrom.secretKeyRef`, steering role content into listed role containers. | The trust premise (cluster-scoped publisher ≈ cluster admin); the `targetContainers` entry is the reviewable consent line. The reverse direction is role-authored on every channel, the role author's decision (Consent and Trust). |
| Silent drops: an unknown capability name is dropped (runtime EPERM, no event); a cross-profile name collision skips a container. | Documented above; the cross-profile skip emits a render-time warning event (alpha); the unknown-name drop stays undetectable by design: the renderer holds no capability list, the runtime's EPERM is the signal, exactly as for hand-written pod specs. |
| A compromised publisher silently editing a live profile to push new content into already-consenting workloads. | Structurally closed from the alpha: a referenced profile's spec cannot change and it cannot be deleted; admission rejects both, registered `failurePolicy: Fail` so a down webhook blocks rather than passes. The exceptions are the narrow reference-creation interleavings accepted in Profile Mutability: one first-renders newer content, indistinguishable from a pre-reference edit; one fails its next render (`EngineRuntimeRenderFailed`), or, given a same-name recreate, silently consumes the recreated content; and one drifts content on later re-renders, with the controller's watch warning event as the signal. New content requires a new profile object plus an explicit reference edit per consuming role, each an auditable re-consent. |
| The immutability webhook configuration is uninstalled or misconfigured, letting blocked edits and deletes through. | Fail-closed registration: a down or unreachable webhook blocks the write rather than passing it. An uninstalled or misconfigured one leaves the controller's CERP watch as the detector; generation-vs-`referencedGeneration` drift (Reference Tracking) and a warning event leave evidence, not silence. The frozen-profile constraint is never an outage, since the new-profile-plus-migration remedy needs no special permissions. |

## Test Plan

### Unit Tests

- **Effective set and scope ownership**: resolver expansion per pattern
  (leader-only absent-component default included); intersecting same-profile
  pairs as render errors; disjoint leaderWorkerPattern mix legal and
  byte-identical to its all-scoped spelling; compatibility duplicates legal;
  standalone `component: <role name>` including non-DNS-label names;
  `targetContainers` without `component` under standalonePattern attaching to
  the role's component; unknown `component` (e.g. `ghost` under
  leaderWorkerPattern) failing the plan-time vocabulary check; every role-side
  invariant additionally rejected at admission.
- **Entry resolution and consent**: role-declared entries (same-name
  precedence, cross-profile rejection, coupled consent); profile-declared
  entries firing only their own `extraPatches`, the profile's patches never
  firing at its own containers; profile-injected target rejection: a name
  injected only by a different reference or profile, while this reference's own
  profile-declared containers, init containers included, remain legal targets;
  role-side unknown target; cross-profile name-collision skip with warning
  event; unaimed-patch warning.
- **Role content into profile-declared containers**: a model-cache PVC into a
  profile init container; a `secretKeyRef` env value into a profile container; a
  patch volumeMount naming a role-declared volume winning over a same-named
  profile volume.
- **volumeMount rules**: full-field match a no-op; partial match a render
  error; the same name at a different mountPath a legal second mount; a mount
  naming a volume absent from the final rendered volume list a render error
  attributed to the patch author; intra-list duplicate keys an error; the
  `rbg-cluster-config` volume mount rejected on both sides.
- **Env resolution rules**: intra-list duplicate env-name creation an error;
  profile-side `/env/0` defaults superseded by a same-named role-template entry
  and effective when the template omits the name; profile-side `-` append onto a
  role-owned name a render error, role-owned meaning the pre-injection template
  and the legacy `engineRuntimes[].containers[].env` names (their merge output
  is role content, so a profile append onto a legacy-declared name errors the
  same way); role-side appended entries winning their name over profile content,
  on a container and a patch-addressed init container alike; role-side `/env/0`
  inserts defaulting behind an existing same-named entry; a `Y=$(X)` consumer
  between a profile entry and a later role append resolving to the earlier
  profile value; a role re-declared `Y=$(X)` appended after the override
  becoming the final `Y`; cross-profile same names resolving positionally by
  reference order; the `EngineRuntimeEnvCollision` warning event firing on every
  cross-source same-name creation with name, sources and winner, and not firing
  for the legacy merge; two references' role-side entries creating one name on
  one container resolving positionally by spelling, the later reference's append
  winning; two `/env/0` head inserts leaving the earlier reference's entry as
  the winner; `RBG_`-prefixed env names rejected on both sides; a profile-side
  env entry on an `envFrom`-carrying target rendering successfully with no
  collision event, the direct entry winning over a same-named `envFrom` value
  by Kubernetes priority (envFrom names are outside the positional rules), and
  the role defense of declaring the name in direct `env` making a profile-side
  append a render error.
- **Patch grammar and element pointers**: profile-side root violations as
  render errors attributed to the profile; path allowlist boundaries;
  element-pointer semantics: `-` append, index insert, past-the-end and
  out-of-int-range rejection; `/args` creation allowed when `command` is set and
  rejected when both are absent; the structured `/command/0` wrap rendering
  identically under every activation shape that sets a command, rejected as a
  profile-attributed render error on an args-only target, asserting the child
  process's actual arguments under an `sh -c` consumer.
- **Application order**: overlapping positional inserts on one container (with
  the `EngineRuntimeWrapShadowed` event); a role-side insert carried by an
  earlier reference landing ahead of a later reference's profile-side insert;
  two profiles wrapping one container with the later reference's wrap outermost.
- **Capabilities pass-through**: names landing in `capabilities.add` verbatim;
  the form warning on lowercase and `CAP_`-prefixed names; well-formed unknown
  names passing silently.
- **Variants and validation**: per-role divergent values via role-side patch
  and via profile variant; the path-allowlist CEL rule in both served
  versions; the presence rule's standalone exemption firing through a
  v1alpha1 write (the webhook validates the converted Hub object, so the
  exemption covers the empty-`components` edge the conversion infers as
  standalone).

### Integration Tests

- Byte-for-byte upgrade tests: a `profileName`-only reference under each
  pattern renders identically to main (golden comparisons, including the
  duplicate-reference case).
- Write-time shape: the scenario matrix through the admission webhooks: the
  standalone exemption accepted; a component-less `targetContainers` under the
  other patterns rejected (RoleBasedGroup and RoleBasedGroupSet group template
  alike, v1alpha1 writes included); duplicate `targetContainers` names
  rejected by the apiserver at write time (`+listType=map`).
- Deprecated-path rejection: the new fields rejected on a role whose workload
  type routes through a deprecated surface (Deployment/StatefulSet, LWS), per
  Non-Goals: at write time by the shared validation function, including the
  annotation flip (a written RoleInstanceSet role flipped to a deprecated
  surface, rejected as a spec update through admission); and at render with
  `EngineRuntimeRenderFailed` for the shape the write-time check cannot see:
  an object written through the webhook-absent window (uninstalled
  configuration, or an old-controller window) whose workload-type annotation
  routes through a deprecated surface; a
  `profileName`-only reference on such a role keeps rendering main's behavior
  verbatim.
- Profile immutability: the webhook rejecting a spec change to a referenced
  profile and admitting a metadata-only change; an unreferenced profile freely
  editable; editability returning when the last reference is removed; DELETE of
  a referenced profile rejected by the same admission check; a zero-replica
  RoleBasedGroupSet whose group template carries the reference counted as live
  by the admission check (no child RBG required); the admission path consulting
  references uncached, a recently created referencing RBG visible to a profile
  update without cache-lag delay; the accepted deletion interleaving: a
  referencing RBG stored after the profile DELETE passed its reference-less
  check, the dangling
  reference failing its next render with `EngineRuntimeRenderFailed`; the
  revision workflow end-to-end: a `v2` profile published, one of two referencing
  roles migrated, the unmigrated role still rendering the frozen original; the
  controller watch emitting the mutation-while-referenced warning event when the
  webhook is bypassed, the same signal that surfaces the accepted update-window
  content drift; reference tracking: `referenceCount` counting
  reference add and remove, the `REFERENCES` printer column rendering,
  `referencedGeneration` recorded on the none-to-referenced transition and
  cleared on the last reference's removal, the `Frozen` condition `True` with
  reason `Referenced` flipping to `SpecChangedWhileReferenced` on a generation
  bump admission did not reject (webhook absent), the drift baseline surviving a
  controller restart and resetting on re-reference; `updateStrategy` still
  accepted, carrying its deprecation marker.
- Component-scoped rendering: a full render with each patch direction carrying
  rules; two references covering one component with patch directions distributed
  across them, rendering in the two-pass order.
- RoleBasedGroupSet propagation: a group template role carrying
  `component`/`targetContainers` deep-copies into each child RBG and renders
  with the same semantics as on a directly written RBG; the role-side invariants
  rejected by the RBGSet webhook at write time.
- Reference lifecycle and legacy coexistence: role-declared target firing;
  reference removal leaving no template residue; legacy `containers` + role-side
  `extraPatches` coexistence ordering, the role-side override matching main's
  legacy-merge outcome; the same-name volume re-backing rendering identically to
  main.
- `component: worker` under leaderWorkerPattern delivering pod-level injection
  to the worker template for the first time.
- SSA-safe rendering and conversion round trips: same-name env entries created
  across the sides preserved verbatim in the rendered template (standard kubelet
  last-occurrence resolution) and reconciling through the RoleInstanceSet
  server-side-apply path; the CERP v1alpha2 → v1alpha1 update → v1alpha2 round
  trip keeping `containerPatches` and the tracking status fields
  (`referenceCount`, `referencedGeneration`, the `Frozen` condition), including
  the v1alpha1 `components: []` edge (Validation Model).
- Fail-closed admission: with the CERP webhook configuration present but its
  endpoint unreachable, a spec update to and a DELETE of a referenced profile
  both rejected by `failurePolicy: Fail` rather than admitted.

### E2E Tests

- A component-scoped reference injects into one component only; patch
  directions with rules on both sides fire on a live cluster.

### Upgrade / Downgrade Drills

- The chart upgrade: a single `helm upgrade` from the previous release
  applying the new CRDs ahead of the controller, pre-existing
  references rendering identically to main throughout; a `helm rollback`
  after the upgrade landing in the old-controller/new-CRD row, safe after the
  documented cleanup. The drills ran that two-pass order as the documented
  exception and were retired with the 0.9.0-alpha.5 release (Implementation
  History).
- A strict write against the pre-upgrade CRD schema rejected as an unknown
  field; a non-strict write pruned to an unscoped reference resolving to the
  default component set, including the pruning shape that surfaces: the pruned
  reference intersecting a surviving scoped reference of the same profile
  failing scope ownership at render.
- A `component: worker` reference with the field stripped resolving
  leader-only under leaderWorkerPattern.
- A standalonePattern reference with `targetContainers` but no `component`
  under the old controller: the stored reference renders main's behavior
  verbatim while its patches silently stop firing, the silent feature loss
  the cleanup drill exists to prevent.
- The cleanup drill: new-field references removed from the spec, the remaining
  spec rendering byte-for-byte as on main; objects written before the CRD
  upgrade rendering identically under the new controller.
- The admission-enabled rollback drill: the CERP
  ValidatingWebhookConfiguration entry removed, the controller image rolled
  back, and CERP updates and deletes then succeeding with no webhook in the
  path; the image re-upgraded and the configuration reapplied from the release
  artifacts as its own step (the controller patches existing webhook
  configurations and never creates them), enforcement's return asserted by
  the rejection firing on a spec edit to a referenced profile.

## Documentation

Documentation ships with the implementation, as part of the alpha:

- An API reference for the two field surfaces on the project website,
  highlighting the path grammar table, the reverse-order wrap convention, and
  the env position spellings (append-to-override, head-insert-to-default,
  consumer re-declaration for `$(VAR)` alignment), plus a migration note from
  the legacy `containers` merge. The CRD Go doc comments remain the normative
  field-level reference.
- The default-delivery tables above (scope per render path, injection
  mechanics) mirror into `doc/features/engine-runtime.md`, that behavior's
  first written record outside this KEP. The mirror also corrects the two
  never-implemented claims the file carries today: `injectContainers`
  mounting volumes into the listed containers (the field stays inert per
  this KEP, removed at the next version boundary) and `RollingUpdate`
  rolling pods on profile changes (deprecated by the revision workflow), so
  the feature doc and the shipped behavior agree from the first release.

## Graduation Criteria

Alpha (v0.9.0):

- [ ] Field surfaces landed: CERP `spec.containerPatches`; RBG `component`,
  `targetContainers` entries with `extraPatches` (v1alpha2 + v1alpha1 mirror via
  `convertEngineRuntimes`)
- [ ] Validation generated into both served schemas: the five-root path
  allowlist as the one CEL rule, the DNS-label entry-name rule, list bounds
  and the `op` enum as OpenAPI-native shape rules; the role-level cross-field
  presence rule enforced in the admission webhooks instead — its CEL form
  exceeds the apiserver's per-CRD cost budget, pinned by the envtest spec
  "KEP-531 presence rule placement"
- [ ] Shared validation function wired at all call sites (RoleBasedGroup and
  RoleBasedGroupSet webhooks with `failurePolicy: Fail`, resolver backstop); a
  child RBG carries `component`/`targetContainers` from the group template
- [ ] Render passes in the fixed order (stage-3 profile passes before stage-4
  role passes, `engineRuntimes` list order), errors attributed to the authoring
  object
- [ ] Warning events: `UnaimedContainerPatch`, `EngineRuntimeRenderFailed`,
  `EngineRuntimeNameCollision`, `EngineRuntimeEnvCollision`,
  `EngineRuntimeWrapShadowed`, the capability form-hazard warning, and the
  label-backfill diagnostics `EngineRuntimeLabelBackfillSkipped` and
  `EngineRuntimeLabelBackfillFailed`
- [ ] CERP immutability admission deployed with the controller, registered
  `failurePolicy: Fail` from the alpha: spec updates and DELETEs to
  referenced profiles rejected; no warning-window staging, opt-out flag, or
  in-use finalizer; plus the mutation-while-referenced controller warning
  event and the reference tracking (status `referenceCount` with its
  `REFERENCES` printer column, `referencedGeneration`, the `Frozen`
  condition) maintained in both served schemas
- [ ] `updateStrategy` deprecated in both served versions (`Deprecated:`
  doc-comment markers rendering into the OpenAPI descriptions; the schema-level
  `deprecated: true` flag would need CRD post-processing and is not required)
- [ ] envtest suite green: unit, admission, render semantics, v1alpha1↔v1alpha2
  round-trip conversion
- [ ] e2e: the user stories above exercised on a cluster, spanning the
  leader/worker, standalone and warning/error shapes
- [ ] Documentation delivered: the website API reference and the
  `doc/features/engine-runtime.md` mirror with its two claim corrections

## Upgrade / Downgrade Strategy

The feature ships as two independently versioned pieces: the CRD schema
(additive v1alpha2 fields plus their CEL rules) and the controller image (the
renderer). Every scenario below is a combination of their versions.

| controller | CRD | behavior |
|---|---|---|
| old | old | main, exactly. |
| new | old | Unscoped references only: `profileName`-only references render identically to main. New fields cannot be stored: a strict client is rejected with `unknown field`, the correct outcome; a non-strict client has `component` silently pruned and stores an active **unscoped** reference, the same hazard and mechanism as the CRD rollback in the Downgrade section below. Where the pruned reference's default set intersects a surviving component-scoped reference of the same profile, scope ownership turns the silent change into a render error, the one pruning shape that surfaces. |
| old | new | Fields are storable but ignored: a `component: worker` reference silently degrades to the pattern's default component set (the injection moves from worker to leader), and the new patch fields on both sides are stored but never fire. **The most dangerous combination** once the new fields are stored — a `helm rollback` after the upgrade lands in it (Rollback below). |
| new | new | Full semantics. |

**Upgrade: one `helm upgrade`, CRDs first.** The chart's CRD upgrader Job runs
as a `pre-upgrade` hook (`deploy/helm/rbgs/templates/crd-upgrade/crd-upgrade.yaml`),
so a single `helm upgrade` applies the CRDs ahead of the controller: the order
every release upgrades in, and the one the upgrade-compatibility suite
(`test/e2e/upgrade`) exercises. When the upgrade begins no object carries the new fields: the
previous schemas declare none of them and preserve no unknown fields, so every
earlier write pruned them. Every pre-existing reference therefore renders as
on main across the upgrade (Compatibility Guarantees #1). The one rule: write
`component`, `targetContainers` and `containerPatches` only once the upgrade
has completed — until then the previous controller doesn't know them: it
renders a new reference across the pattern's default components, and its own
updates to a RoleBasedGroup can drop them.

The reverse order, controller first, is not supported: the new controller
persists state the previous release's CRDs prune — this KEP's CERP tracking
status on every earlier release, and on hops from v0.8.0 and earlier also
`RoleInstanceSet.status.rolloutReplacementState` and
`RoleInstance.status.lastReadyGeneration` (the v0.9.0-alpha.4 CRDs already
carry both), whose pruning stalls surge rollouts and loses restart policies'
readiness record.

**What goes live when.** Everything goes live with the upgrade: the
immutability admission once the new controller serves the CERP webhook entry
the same upgrade applies; the persisted reference tracking with the new
controller's startup reconcile; adoption, per workload (`component` or
`targetContainers`, never cluster-wide), when the workload spec first carries
them. Until the new controller serves that entry, its `failurePolicy: Fail`
means CERP updates and deletes are rejected rather than slipping past
unvalidated — retry them once the upgrade has completed.

**The label backfill is one deliberate upgrade-time write.** A pre-existing
referencing object gets the `has-engine-runtimes` label on the profile
controller's first reconcile. Before patching, the controller runs the
mutating defaulter on a copy; if that would also change `spec`, it skips the
object, emits an `EngineRuntimeLabelBackfillSkipped` warning, and leaves the
object unlabeled so admission keeps the unscoped fallback. Repeated patch
failures emit one `EngineRuntimeLabelBackfillFailed` warning and keep
retrying, 30 seconds after the warning and then twice as long after each
further failure up to every 5 minutes, until the patch succeeds, leaving the
gate unconverged in the meantime. A change to the object's spec triggers one
attempt at once without restarting that schedule, so an object that is being
autoscaled still backs off. A later user write heals the stored spec and
labels the object through the normal admission path.

**Rollback.** `helm rollback` restores the previous controller and webhook
configuration but keeps the new CRDs, because the CRD upgrader runs only on
install and upgrade. It lands in the old-controller/new-CRD row with whatever
new-field usage exists, so the Downgrade procedure below applies, cleanup
first.

**Webhook configuration.** The CERP
webhook entry ships as a release artifact (chart /
`config/webhook/manifests.yaml`) applied at install time; the controller
image never creates or restores it, so re-enabling admission after an entry
removal means re-applying the configuration, not rolling the image forward
alone.

**Downgrade.** Running pods are untouched: the render rewrites the workload
template on every reconcile, but the difference reaches pods only through the
workload's own rollout, as any template change does. Two rollback depths:

1. **Controller only (CRD retained):** remove the CERP webhook entry **first**.
   The ValidatingWebhookConfiguration survives the image swap; under its
   `failurePolicy: Fail` the old image cannot serve the endpoint, so every CERP
   update and delete fails admission rather than reopening. Re-upgrading the
   controller restores the image's handlers but cannot reinstall the entry
   (the controller patches existing webhook configurations and never creates
   them), so re-enforcement re-applies the ValidatingWebhookConfiguration
   from the release artifacts. Then the fields persist in storage: semantics
   are silently lost and scoped references silently change scope (the
   old-controller row). The immutability rule leaves with the controller
   image, so referenced profiles silently reopen for in-place edits (nothing
   stores the freeze). No finalizer exists, so nothing strands; re-upgrade
   plus the configuration re-application restores everything with no residue.
2. **Controller and CRD: clean up before downgrading.** Remove the references
   that use the new fields from the Role specs and confirm no CERP carries
   `containerPatches`. Both failure modes are silent scope changes, not clean
   feature loss: the old controller ignores `component`, and once the CRD is
   rolled back, subsequent writes prune the field itself, so a pruned scoped
   reference becomes a permanently unscoped active reference.

A cluster whose references set only `profileName` can downgrade at any depth,
always safely, rendering identically to main.

**Version skew.** The feature is purely render-time and produces standard pod
specs, so kubelet and core-control-plane skew are irrelevant. The only skew
surfaces are the controller×CRD matrix above and one deliberate exception: the
immutability admission ships with the controller image and binds on the
**pre-existing** CERP fields too, so any new-controller row freezes referenced
profiles regardless of CRD version. The persisted reference tracking needs
the new CRD: on the old one, reachable only through the unsupported
controller-first order, its status fields are pruned and the drift warning
never fires. The drift warning and the freeze admission are also the two
behaviors a controller rollback removes — the unconsented content drift this
KEP exists to prevent is only caught while the new controller runs.

## Feature Enablement and Rollback

**How can this feature be enabled / disabled in a live cluster?** Other: the
controller has no feature gates and no opt-out flag for the field surfaces or
the immutability subsystem. Enablement installs the upgraded CRD schema and
controller image; disablement reverts them (Upgrade / Downgrade Strategy
above). The effective alpha gate is RBAC on CERP writes plus referencing: a
cluster that writes no new field and neither edits nor deletes a referenced
profile sees no new rendered-workload behavior. Two non-rendered surfaces do
appear for pre-existing references: the CERP status fields and the
`REFERENCES` printer column, display and detection only (Reference Tracking),
which rendering never consults. CERP write verbs must stay restricted to
cluster-admin-equivalent principals (the Consent and Trust premise; no in-API
mitigation exists below that trust level). Both require a rolling restart of
the controller (a custom operator), not node downtime or reprovisioning.

**Does enabling the feature change any default behavior?** Rendering: no. A
`profileName`-only reference renders byte-for-byte as on main (Compatibility
Guarantees #1), and a pre-upgrade cluster stores exactly the fields the old
renderer read; the new CERP status fields and the `REFERENCES` printer column
do appear (display and detection only, never consulted by rendering). The one
write-path change is deliberate: once the new controller
runs, spec changes to and deletion of referenced profiles are rejected at
admission, where they were previously freely editable. That edit is the
unconsented content drift this feature exists to prevent; the publisher's
remedy (publish a new profile, migrate references) is available from the same
moment, and with both served versions alpha and the profile feature of no
known adoption, no existing reference is expected to experience it; a
referencing cluster's remedies are removing the reference or rolling back
the webhook entry, as in the Upgrade / Downgrade Strategy.

**Can the feature be disabled once it has been enabled?** Yes, but not for
free. Disabling reverts the cluster to the old-controller row: a silent scope
change for every scoped reference and lost patch content for every workload
using the new fields, published at the next workload update or re-render. The
safe procedure is the downgrade cleanup above. Re-enablement is lossless when
the CRD was retained; after a CRD rollback the pruned specs must be rewritten.

## Alternatives Considered

- **Admission-time MutatingWebhook.** Inject patches at admission time, not at
  render. Pros: errors surface synchronously at write time. Cons: the stored
  object stops being authoritative; behavior depends on webhook availability.
  Rejected.
- **Typed per-surface fields instead of inline RFC 6902.** Structured fields
  (`commandAppend`, `env: []corev1.EnvVar`, ...). Pros: value shape validates at
  write time. Cons: forfeits the standard grammar, the oneOf extension point for
  future patch formats, and JSON tooling familiarity; the trade is schema-less
  values whose shape fails at render with author attribution. Rejected.
- **Reference-side field model: two fields, a `patchContainers` consent list
  gating the profile's rules, plus per-rule `containerPatches` entries each
  naming their target.** Pros: consent and the role's own rules stay separate
  concerns. Cons: two fields to review per reference; per-rule targeting
  re-encodes container names the role already knows; role rules aimed at
  profile-declared containers would rely on the legacy `containers` merge alone,
  which no-ops for init containers and cannot deliver mounts. Superseded by
  consolidation into `targetContainers` with per-entry `extraPatches` (adopted):
  one reviewable entry per container holds consent, profile delivery and role
  rules; `+listType=map` rejects duplicate names; the cross-field presence rule needs
  one list-scan term per entry, plus the standalone exemption. Accepted cost:
  role patches on a role-declared container imply consent to the profile's
  patches there, tolerable because role patches land after the profile's and an
  appended entry always wins its name; consent never weakens the role author's
  final word. Two firing rulings follow. The profile's `containerPatches` fire
  at role-declared entries only; an entry naming a profile-declared container
  receives just its own `extraPatches`, so a publisher's engine-side wrap cannot
  land around its own sidecar's command. Profile-declared names stay legal
  entries: the forward-compat channel for the day `containerPatches` replaces
  the legacy `containers` merge, since role-to-profile-container configuration
  must survive that deprecation. A target-less role-side grammar stays rejected:
  addressing and override are orthogonal, and the role knows its container
  names.
- **A `containers []corev1.Container` extension.** Enrich the legacy merge
  grammar instead of a patch list. Pros: no new field surface. Cons: keeps the
  imprecise full-object shape; activating today-inert fields (`volumeMounts` and
  kin are accepted but ignored) would change the rendered output of stored
  objects. Rejected.
- **A symmetric root allowlist (both sides, all five roots).** Pros: one grammar
  for both sides; no side-asymmetry rule to teach. Cons: a profile-side rule is
  target-less: the publisher cannot see how the consumer wrote the container
  (`command` only, `command` + `args`, or `sh -c "<script>"`); an appended arg
  in the `sh -c` shape becomes the script's `$0`, silently ignored; even an
  append-only relaxation (profile-side `/args/-` permitted, indexes still
  refused) keeps that hazard. Rejected in favor of the side-asymmetric split,
  with one carve-out: the `/command/0` boundary wrap, identical in effect
  under every shape that sets a command (an args-only or bare target is a
  profile-attributed render error, not a silent miswrap), is the profile
  side's only argv vehicle; without it, activation
  argv has no one-place, publisher-owned delivery channel (#531's headline
  GPU-driver wrap).

## Future Work

- An explicit opt-out of pod-level injection, added later as an opt-in field;
  the absent-field default never moves.
- Removing the inert `injectContainers` and the deprecated `updateStrategy` at
  the next API version boundary (v1alpha3 or the beta).
- Deprecating the legacy `containers` field once `containerPatches` covers its
  use cases; role-to-profile-container configuration then rides
  `targetContainers` entries naming profile-declared containers, kept
  addressable from day one.
- The reserved `replace` op, and a **join** op beside it: value-level
  concatenation for PATH-like names (`LD_LIBRARY_PATH`, `LD_PRELOAD`), the
  render-time composition no positional `add` can express, removing the
  whole-value caveat the wheel and interposition stories above carry; until
  then the wrapper convention and role-side composition over
  profile-delivered names cover it. A sugar op for the structured wrap
  (three entries today, reverse order) if verbosity proves costly.
- A warning for the silently skipped legacy override.
- A status condition for render outcomes: warning-class signals such as
  `UnaimedContainerPatch` on RoleBasedGroup conditions rather than transient
  events, if a queryable, persistent signal proves necessary. Today every
  render outcome is an event, matching main's pattern of conditions carrying
  runtime readiness only.
- Multi-tenant trust: clusters that cannot grant a single cluster-scoped
  publisher cluster-admin-equivalent trust across every consuming namespace
  need their own answer; none is planned here.
- A pod-level patch pass, if a consumer for pod-spec mutation appears.

## Implementation History

- 2026-10-26: KEP created.
- 2026-11-11: Merged after review (#548).
- 2026-11-18: Implemented (#571): the field surfaces, the render pipeline,
  the CERP immutability admission and reference tracking, the envtest suites
  and the real-cluster upgrade drills. One deliberate deviation from the text
  as merged: the cross-field presence rule ships in the admission webhooks
  and the render-time re-run instead of the RoleSpec CEL rule — the CEL form
  exceeds the apiserver's per-CRD cost budget by more than 100x (Validation
  Model).
- 2026-11-19: KEP text amended for the webhook placement of the presence rule,
  and the documented upgrade changed to a single `helm upgrade` (#601).
- 2026-11-20: The drill suite is retired with the 0.9.0-alpha.5 release — the
  first release shipping KEP-531 — per the retirement note the `e2e-drills`
  workflow carried since #571: the pre-KEP → KEP hop the drills rehearsed is
  now a released upgrade path. Removed: `test/e2e/drills`, the `e2e-drills`
  CI job, `make test-e2e-drills`, and the drill-only parameterization in
  `test/e2e/upgrade` (the `harness.go` aliases, `runHelmUpgradeWith`,
  `waitForUpgradeReadyFor`); the image-pull-secret fixes that rode the same
  change stay.
