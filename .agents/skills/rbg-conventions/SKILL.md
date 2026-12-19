---
name: rbg-conventions
description: Development and code-review conventions for the RBG (RoleBasedGroup) operator, distilled from past PR reviews, with kubectl checks to verify them on a cluster. Use when adding or changing API fields or CRDs (v1alpha1/v1alpha2), defaults, validation, webhooks or conversion; when changing what the controller renders or writes (RoleInstanceSet or pod templates, labels, annotations, env, status, revision hashes); when touching the Helm chart, manifests, RBAC or codegen; when writing tests or KEPs; when verifying that an upgrade or binary swap leaves workloads untouched; and when reviewing an RBG pull request, evaluating other reviewers' comments, or judging merge readiness.
license: Apache-2.0
compatibility: Agent-neutral (Agent Skills format). The verification scripts need bash, kubectl and jq; the cluster cases need a namespace you own and, for controller cases, a controller scoped to that namespace and no unscoped RBG controller on the cluster.
---

# RBG development and review conventions

Every rule here was missed at least once in a past RBG review. Before writing or reviewing code in
an area, read the matching file in `references/`. The `scripts/` directory has checks that prove
the most important rules on a cluster. Each one is described, with its last verified result, in
[verification-cases.md](references/verification-cases.md).

## Facts that are easy to get wrong

- The API group is `workloads.x-k8s.io`, and labels and annotations use the
  `rbg.workloads.x-k8s.io/` prefix.
- New fields go only into v1alpha2 types. v1alpha2 is the storage version of the kinds that have
  both versions (RoleBasedGroup, RoleBasedGroupSet, RoleBasedGroupScalingAdapter,
  ClusterEngineRuntimeProfile). `v1alpha1` is deprecated: keep it round-trippable and add nothing to
  it.
- New features target RoleInstanceSet. As of v0.10.0 the deprecated Deployment, StatefulSet and
  LeaderWorkerSet role types were removed: `--enable-deprecated-workload-types` no longer exists,
  admission and controller preflight reject every non-RoleInstanceSet selector, and upgrades freeze
  stored mixed-backend objects behind an InvalidSpec blocker instead of reconciling them.
- The minimum Kubernetes version is 1.28. That means no CRD validation ratcheting by default and no
  ValidatingAdmissionPolicy. Envtest and CI default to 1.31.
- Admission can be bypassed: `--enable-webhooks=none` is a local-debugging mode. The controller
  must fail safely on invalid objects.
- Restarting an inference role is expensive (model reload, GPU rescheduling). An unintended rollout
  is an outage, not noise.

## Golden rules

1. **A controller upgrade changes nothing for objects that don't use the new feature.** No new
   revisions, no Pod restarts or in-place updates, no Service rewrites. The only exception is a
   deliberate one-hop migration that maintainers agreed to, that is documented, and that is
   recorded in `test/e2e/upgrade/profile.go`. See
   [upgrade-compatibility.md](references/upgrade-compatibility.md).
2. **A new optional field under an already-stored parent is dropped by `omitempty` when unset and
   has no schema default.** Use a `*T`, or a string, slice or map whose empty value means unset;
   never a non-pointer struct. Apply defaults in Go getters. Write the field into templates only
   when the user set it.
3. **Never reinterpret an unset field for existing objects** unless it is a recorded migration as
   in rule 1. New behavior is opt-in, and tightening goes warn first, then deny.
4. **Never tighten validation that stored objects may already violate.**
5. **Pin content read from referenced objects:** snapshot it, put it into the revision, or keep it
   immutable while referenced. Never re-render it silently from the live object.
6. **One writer style per set of fields.** Fields the controller renders through server-side apply
   are never also written with a typed Create, Update or merge patch. Elsewhere, follow the object's
   existing writer.
7. **Preconditions must not trip on the controller's own writes.**
8. **Isolate failures and keep load flat.** Unrelated roles can't block each other (dependency order
   still applies), no broad requeues, and events fire only on transitions.
9. **`Ready` keeps its meaning, and status can be rebuilt from observation.**
10. **The chart, `config/`, `deploy/kubectl` and generated code move together.** Flipping a chart
    default changes behavior at upgrade time.
11. **Every fix has a regression test that fails on the base branch.** Prove API-server behavior in
    envtest against `main`.
12. **Verify before asserting.** Cite `file:line`, make docs and KEPs match `main`, and test whatever
    reading alone can't settle, against real behavior.
13. **Review independently first, then compare.** Write down your own findings before you read other
    reviews. Then judge every other reviewer's point on its diagnosis, severity and fix, with
    evidence, not by who raised it. See [review-playbook.md](references/review-playbook.md).

## Checklists

### Adding or changing an API field

- [ ] The field is in v1alpha2 only. If its parent is already stored, it is `+optional` with
      `omitempty`, and its type is a `*T`, or a string, slice or map whose empty value means unset.
- [ ] No `+kubebuilder:default` on a field whose parent already exists in stored objects, even
      inside an optional struct that some objects already set. The API server applies defaults on
      read. Defaults that ship together with a brand-new optional struct are fine.
- [ ] The default lives in a Go getter. Add a `GetRaw*` getter if callers must tell "set" from
      "defaulted".
- [ ] When the field is unset, existing objects render byte-identical templates and keep their
      revision hashes. Prove it with a test against fixtures emitted by the released code, like
      `TestRoleInstanceSetReconciler_RestartPolicyUpgrade`.
- [ ] New validation can't reject objects that are already stored.
- [ ] CEL rules are bounded.
- [ ] Unknown values fail validation instead of being ignored.
- [ ] Conversion doesn't materialize defaults, and a v1alpha2 → v1alpha1 → v1alpha2 round trip
      leaves the stored object unchanged (`scripts/v1alpha1-roundtrip.sh`). On `main` today it
      doesn't: accepted writes rewrite every role and lose configured backoff delays and
      `activateAfter`, and customComponentsPattern roles are rejected outright (VC-5, #580).
- [ ] `make manifests generate` has been run, the chart and kubectl manifests are updated, and new
      verbs have RBAC markers.
- [ ] The docs (`README.md` and `README-zh_CN.md`) and the release note describe what happens to
      existing objects.

### Changing what the controller renders or writes

- [ ] For RBGs that don't use the change, nothing new appears in `spec.roleInstanceTemplate` or in
      pod templates (fields, labels, env, sidecars, injected scheduling fields), and Services are
      unchanged. Never stamp existing templates; stamp Pods when they are created.
- [ ] Rollout checks compare RoleInstanceSet revisions and Pod `controller-revision-hash` labels,
      not only Pod UIDs. Metadata-only template changes are applied in place, and role hashes
      don't cover rendering (VC-3).
- [ ] Unset fields keep their old interpretation.
- [ ] No rendering from live referenced objects that are neither watched nor hashed.
- [ ] Fields rendered through SSA applyconfigurations have no second writer, and new status fields
      reach every writer of that status.
- [ ] Services, StatefulSets and Deployments you create carry `rbg.workloads.x-k8s.io/group-name`.
      Without it the cache hides them.
- [ ] Every new input is watched. `RBGPredicate` enqueues only changes to an RBG's spec, labels and
      annotations.
- [ ] Unrelated roles stay isolated (dependency order still applies), there is no new periodic
      requeue, and events fire only on transitions.
- [ ] Upgrade safety is shown in one of these ways:
  - a hash comparison in a unit test or envtest
  - a binary swap checked with `scripts/rbg-snapshot.sh` and `scripts/rbg-compare.sh`
    (see [verification-cases.md](references/verification-cases.md))
  - `make test-e2e-upgrade` pointed at your build with `RBGS_TO_REPO`/`RBGS_TO_TAG`, plus
    `RBGS_CRD_UPGRADE_REPO` if the CRD upgrader changed

### Chart, manifests and release plumbing

- [ ] The Helm chart, `config/` and `deploy/kubectl/manifests.yaml` agree. Webhook configurations are
      hand-maintained in the chart.
- [ ] Default flips are guarded, for example by a pre-upgrade check, and install paths without hooks
      stay safe.
- [ ] Images are bumped everywhere together, and the window with old and new versions side by side is
      considered.
- [ ] `make test-chart` and `helm lint` pass. `make test-chart` needs helm 3.10 or later and skips
      without helm.
- [ ] A maintainer has run `/release-test`. Except for its `pod-cache` leg, it installs the
      published images, so it checks release plumbing, not the PR's controller.

### Reviewing a pull request

- [ ] Do your own pass before reading any other review: the PR description, the linked issue or
      KEP, the diff and the code around it. Question the design too, not only the code. Write your
      findings down, each marked settled or open. If you were handed another review's points, read
      only those until you have your own view.
- [ ] Walk the checklists above for every area the diff touches.
- [ ] Then read every other review: maintainers, Copilot and other bots, the author's replies and
      earlier rounds. Judge each point on its diagnosis, severity and fix, work out why you missed
      what they found, and add to an existing thread instead of duplicating it.
- [ ] Test every open point, yours or theirs, with the cheapest check that decides it: a direct
      reproduction, a unit test, envtest A/B against `main`, or a cluster when kubelet, scheduler or
      GC matter. Use real outputs and show that the test can fail. State each finding's evidence
      level, and name the test for anything you couldn't run.
- [ ] Before a merge verdict on a PR that changes runtime behavior (controller, rendering, webhooks,
      chart or upgrade), run it on the remote cluster in your kubeconfig with kubectl, following
      [verification-cases.md](references/verification-cases.md). Docs-only and test-only PRs can
      skip this; the verdict says so.
- [ ] Write a verdict line, a findings table with `file:line` and a concrete fix, your verdict on
      each other reviewer's point, what you verified, and what you didn't run. Report non-blocking
      findings too, as nits or follow-ups.
- [ ] Keep it a draft. Post, approve or merge only on explicit instruction, and write GitHub comments
      in English.

## References

| File | Read when |
|---|---|
| [upgrade-compatibility.md](references/upgrade-compatibility.md) | any change to a field, default, rendering, conversion or controller default; anything that could roll existing workloads |
| [api-and-admission.md](references/api-and-admission.md) | API shape, validation and CEL, conversion, webhooks, status and conditions, codegen markers |
| [controller-patterns.md](references/controller-patterns.md) | reconciler write paths, SSA and managedFields, preconditions, requeues, events, adoption, watches, cache |
| [build-test-release.md](references/build-test-release.md) | codegen, Helm chart, manifests, RBAC, make targets and CI, test expectations, commits and PRs |
| [review-playbook.md](references/review-playbook.md) | reviewing a PR or KEP: your own pass first, then comparing with and testing other reviewers' points; output format, posting, merge readiness |
| [verification-cases.md](references/verification-cases.md) | proving a rule on a real cluster or a local API server: the cases, how to run the scripts safely, and what each one last showed |

For how the code works (reconcile flows, code locations, labels and other data contracts), read the
architecture pages in [doc/dev/architecture/](../../../doc/dev/architecture/README.md). They describe
facts and point back here for the rules.

## Maintaining this skill

- The skill lives in `.agents/skills/` so that agents other than one vendor's find it. The root
  `AGENTS.md` points here for agents that don't load skills. Keep the text free of
  agent-specific tool names.
- Add a rule only when it applies beyond one PR, and cite that PR (`#NNN`) as evidence.
- Keep descriptions of how the code works in `doc/dev/architecture/`, and keep rules here; link
  between them instead of copying.
- Point to files and functions on `main`, not line numbers, and re-check the pointers when code
  moves.
- When you rerun a verification case, update its "Last verified" entry.
- After changing a script in `scripts/`, run `scripts/selftest.sh`. It needs no cluster.
- Keep this file short. Detail belongs in `references/`.
