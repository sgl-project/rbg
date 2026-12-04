#!/bin/bash
set -e

# CRDs that require a conversion webhook clientConfig.
# After install/replace, spec.conversion is patched with the correct service
# name and namespace so Kubernetes routes conversion requests to the webhook.
CONVERSION_CRDS=(
  "rolebasedgroups.workloads.x-k8s.io"
  "rolebasedgroupsets.workloads.x-k8s.io"
)

# CRDs that still carry v1alpha1 in spec.versions in v0.10.0, but no longer
# serve it. Their stored data must already be encoded as v1alpha2.
MULTI_VERSION_CRDS=(
  "rolebasedgroups.workloads.x-k8s.io"
  "rolebasedgroupsets.workloads.x-k8s.io"
  "rolebasedgroupscalingadapters.workloads.x-k8s.io"
  "clusterengineruntimeprofiles.workloads.x-k8s.io"
)

# v1alpha1-only CRDs have no v1alpha2 storage version to convert to. v0.10.0
# removes them after confirming that they contain no objects.
REMOVED_ONLY_CRDS=(
  "instances.workloads.x-k8s.io"
  "instancesets.workloads.x-k8s.io"
)

# Namespace and service name for the conversion webhook.
# Override via environment variables when invoking this script.
WEBHOOK_NAMESPACE="${WEBHOOK_NAMESPACE:-rbgs-system}"
WEBHOOK_SERVICE="${WEBHOOK_SERVICE:-rbgs-webhook-service}"

check_stored_versions() {
  for crd in "${MULTI_VERSION_CRDS[@]}"; do
    if ! kubectl get crd "$crd" >/dev/null 2>&1; then
      continue
    fi
    versions=$(kubectl get crd "$crd" -o jsonpath='{.status.storedVersions}')
    if [[ "$versions" != "[v1alpha2]" ]]; then
      echo "ERROR: CRD $crd has storedVersions=$versions, want [\"v1alpha2\"]" >&2
      echo "Rewrite every object through the v1alpha2 endpoint, then remove v1alpha1 from status.storedVersions." >&2
      exit 1
    fi
  done
}

check_and_remove_v1alpha1_only_crds() {
  for crd in "${REMOVED_ONLY_CRDS[@]}"; do
    if ! kubectl get crd "$crd" >/dev/null 2>&1; then
      continue
    fi
    resource=${crd%%.*}
    if ! objects=$(kubectl get "$resource.workloads.x-k8s.io" -A -o name 2>/dev/null); then
      echo "ERROR: cannot list $resource to check CRD $crd" >&2
      exit 1
    fi
    count=$(printf '%s\n' "$objects" | grep -c '.' || true)
    if [[ "$count" != "0" ]]; then
      echo "ERROR: v1alpha1-only CRD $crd still contains $count object(s)" >&2
      echo "Delete or migrate all $resource objects before upgrading to v0.10.0." >&2
      exit 1
    fi
    echo "Deleting empty v1alpha1-only CRD: $crd"
    kubectl delete crd "$crd"
  done
}

invalid_role_inventory() {
  if ! inventory=$(kubectl get rolebasedgroups,rolebasedgroupsets -A -o json 2>/dev/null); then
    echo "ERROR: cannot list RoleBasedGroups or RoleBasedGroupSets" >&2
    return 1
  fi
  printf '%s' "$inventory" | jq -r '
    .items[] as $item
    | ($item.spec.roles // $item.spec.groupTemplate.spec.roles // [])[] as $role
    | (($role.annotations["rbg.workloads.x-k8s.io/role-workload-type"] // "")
      | if . == "" then "workloads.x-k8s.io/v1alpha2/RoleInstanceSet" else . end) as $workload
    | select($workload != "workloads.x-k8s.io/v1alpha2/RoleInstanceSet"
      or ($role.standalonePattern == null
          and $role.leaderWorkerPattern == null
          and $role.customComponentsPattern == null))
    | "\($item.metadata.namespace)/\($item.metadata.name) role \($role.name) is invalid"
  '
}

check_invalid_roles() {
  if ! kubectl get crd rolebasedgroups.workloads.x-k8s.io >/dev/null 2>&1; then
    return
  fi
  inventory=$(invalid_role_inventory)
  if [[ -n "$inventory" ]]; then
    echo "ERROR: invalid roles remain in RoleBasedGroup / RoleBasedGroupSet objects:" >&2
    echo "$inventory" >&2
    echo "Every role must use workloads.x-k8s.io/v1alpha2/RoleInstanceSet and a deployment pattern before upgrading." >&2
    exit 1
  fi
}

rbg_owned_workload_inventory() {
  if output=$(kubectl get crd rolebasedgroups.workloads.x-k8s.io -o name 2>&1); then
    if ! owners=$(kubectl get rolebasedgroups -A -o json 2>/dev/null); then
      echo "ERROR: cannot list RoleBasedGroups to validate workload owners" >&2
      return 1
    fi
  elif [[ "$output" == *"not found"* ]]; then
    owners='{"items":[]}'
  else
    echo "ERROR: cannot read the RoleBasedGroup CRD: $output" >&2
    return 1
  fi
  if ! inventory=$(kubectl get deployments,statefulsets -A -o json 2>/dev/null); then
    echo "ERROR: cannot list Deployments or StatefulSets" >&2
    return 1
  fi
  printf '%s' "$inventory" | jq -r --argjson owners "$owners" '
    ($owners.items
      | map({key: (.metadata.namespace + "/" + .metadata.name), value: .metadata.uid})
      | from_entries) as $ownerMap
    | .items[] as $item
    | select(any($item.metadata.ownerReferences[]?;
        .kind == "RoleBasedGroup"
        and .controller == true
        and (.apiVersion | startswith("workloads.x-k8s.io/"))
        and ($ownerMap[$item.metadata.namespace + "/" + .name] == .uid)))
    | "\($item.metadata.namespace)/\($item.metadata.name)"
  '
  if output=$(kubectl get crd leaderworkersets.leaderworkerset.x-k8s.io -o name 2>&1); then
    if ! inventory=$(kubectl get leaderworkersets.leaderworkerset.x-k8s.io -A -o json 2>/dev/null); then
      echo "ERROR: cannot list LeaderWorkerSets" >&2
      return 1
    fi
    printf '%s' "$inventory" | jq -r --argjson owners "$owners" '
      ($owners.items
        | map({key: (.metadata.namespace + "/" + .metadata.name), value: .metadata.uid})
        | from_entries) as $ownerMap
      | .items[] as $item
      | select(any($item.metadata.ownerReferences[]?;
          .kind == "RoleBasedGroup"
          and .controller == true
          and (.apiVersion | startswith("workloads.x-k8s.io/"))
          and ($ownerMap[$item.metadata.namespace + "/" + .name] == .uid)))
      | "\($item.metadata.namespace)/\($item.metadata.name)"
    '
  elif [[ "$output" != *"not found"* ]]; then
    echo "ERROR: cannot read the LeaderWorkerSet CRD: $output" >&2
    return 1
  fi
}

check_rbg_owned_workloads() {
  inventory=$(rbg_owned_workload_inventory)
  if [[ -n "$inventory" ]]; then
    echo "ERROR: RBG-owned deprecated workloads remain:" >&2
    echo "$inventory" >&2
    echo "Finish migration and delete these workloads before upgrading to v0.10.0." >&2
    exit 1
  fi
}

check_v1alpha1_cutoff() {
  check_stored_versions
  check_invalid_roles
  check_rbg_owned_workloads
  check_and_remove_v1alpha1_only_crds
}

check_v1alpha1_cutoff

while IFS= read -r -d '' crdfile; do
  cat "$crdfile"
  crdshort=${crdfile#*_}
  case "$(basename "$crdfile")" in
    workloads.x-k8s.io_instances.yaml|workloads.x-k8s.io_instancesets.yaml)
      echo "Skipping removed v1alpha1-only CRD: $crdshort"
      continue
      ;;
  esac
  if [[ $(kubectl get --ignore-not-found -f "$crdfile" | wc -l) -gt 0 ]]; then
    echo "$crdshort found, replacing its crd..."
    kubectl replace -f "$crdfile"
  else
    echo "$crdshort not found, creating its crd..."
    kubectl create -f "$crdfile"
  fi
done < <(find /rbgs/crds -maxdepth 1 -name '*.yaml' -print0)

# Patch spec.conversion on CRDs that use the conversion webhook.
# The base CRD files (from controller-gen) do not include spec.conversion;
# it must be applied separately, mirroring what Kustomize does via
# config/crd/patches/webhook_in_*.yaml.
CONVERSION_PATCH=$(cat <<EOF
{"spec":{"conversion":{"strategy":"Webhook","webhook":{"conversionReviewVersions":["v1"],"clientConfig":{"service":{"namespace":"${WEBHOOK_NAMESPACE}","name":"${WEBHOOK_SERVICE}","path":"/convert"}}}}}}
EOF
)

for crd in "${CONVERSION_CRDS[@]}"; do
  echo "Patching conversion webhook on CRD: $crd"
  kubectl patch crd "$crd" --type=merge -p "${CONVERSION_PATCH}"
done
