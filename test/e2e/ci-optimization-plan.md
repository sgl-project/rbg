# E2E CI Optimization Plan

## Expected results

1. Every eligible PR runs the full default-scheduler suite twice, once per installation method.
   - Helm uses seven parallel slices covering lifecycle, workload, update, rollout, feature, webhook/RBAC and scheduling.
   - Committed manifests use four parallel slices. The first matching label wins in the order `lifecycle`, `rollout`, `update`. All other default specs run in `remaining`.
     Each of the first three slices takes roughly as long as the fourth. Each slice runs serially on its own Kind cluster.
2. The v1alpha1 cutoff, Volcano and scheduler-plugins suites run independently on every eligible PR.
3. Controller and CRD upgrader images are built once per workflow run and reused by every matrix job.
4. Common Kind, LWS, scheduler, image-loading, and RBGS setup is centralized in a composite action.
5. Ginkgo emits JUnit and JSON reports, which are uploaded even when tests pass.
6. Jobs have bounded timeouts, matrix job timeouts exceed their Go test timeouts so cancelled runs can still emit diagnostics, and a newer push to the same PR cancels the older run.
7. Timing-sensitive tests carry explicit labels and run serially within their slice.
8. No issue-comment command or PR label is used to select whether a suite runs.

## Verification

- Static workflow validation
  - `yamllint -s .github/workflows/e2e-test.yml .github/actions/setup-e2e-cluster/action.yaml`
  - `git diff --check`
- Unit and compile checks
  - `go test ./test/e2e/... -run '^$'`
  - `make test-e2e-matrix-coverage`
- Full and focused e2e checks on a dedicated cluster with RBGS
  - `make test-e2e`
  - `make test-e2e E2E_LABEL_FILTER='update && !rollout && !lifecycle && !volcano && !scheduler-plugins && !v1alpha1'`
- CI validation
  - `Build E2E images` completes once.
  - Both matrices run without a label or comment.
  - Each slice uploads separate JUnit and JSON reports.
  - The `Manifest installation e2e` check requires all manifest slices to pass.
  - The coverage guard compares each matrix independently with the default filter (`!volcano && !scheduler-plugins && !v1alpha1`) and rejects duplicate manifest specs.

## Implemented scope

- Kept `v1alpha1`/`compat` specs for older releases and moved cutoff checks into a separate job.
- Added functional, rollout, workload, feature, webhook, RBAC, scheduler, slow, and serial labels to v1alpha2 suites.
- Added a build-once `e2e-images` artifact job.
- Added a reusable `.github/actions/setup-e2e-cluster` composite action for Kind, LWS, Volcano, scheduler-plugins, image loading, and RBGS installation.
- Split both Helm and committed-manifest runs into parallel matrices.
- Added retries for the LWS registry pull and webhook caBundle injection checks, addressing the setup failures observed in the first CI run.
- Added a no-cluster Ginkgo dry-run guard that fails CI when a spec is not covered by the matrix filters.
- Added setup and reporting timeout headroom for matrix jobs and validates every webhook caBundle and all expected CRDs.
- Added Ginkgo JUnit/JSON reports to e2e Make targets.
