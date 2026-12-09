#!/bin/bash
set -euo pipefail

# CRDs that require a conversion webhook clientConfig.
# After install/replace, spec.conversion is patched with the correct service
# name and namespace so Kubernetes routes conversion requests to the webhook.
CONVERSION_CRDS=(
  "rolebasedgroups.workloads.x-k8s.io"
  "rolebasedgroupsets.workloads.x-k8s.io"
)

# v1alpha1-only CRDs are not served by v0.10.0. controller-gen still emits their
# manifests from the retained v1alpha1 Go types (kept as the decode/recovery
# path), so the upgrade image carries the files but must not install or replace
# them. Existing CRDs are deleted by the operator as part of the migration
# guide; skipping them here never recreates them on a fresh or upgraded install.
REMOVED_ONLY_CRDS=(
  "instances.workloads.x-k8s.io"
  "instancesets.workloads.x-k8s.io"
)

# Namespace and service name for the conversion webhook.
# Override via environment variables when invoking this script.
WEBHOOK_NAMESPACE="${WEBHOOK_NAMESPACE:-rbgs-system}"
WEBHOOK_SERVICE="${WEBHOOK_SERVICE:-rbgs-webhook-service}"

is_removed_only_crd() {
  local crd="$1"
  for removed in "${REMOVED_ONLY_CRDS[@]}"; do
    if [[ "$crd" == "$removed" ]]; then
      return 0
    fi
  done
  return 1
}

while IFS= read -r -d '' crdfile; do
  crdname=$(basename "$crdfile" .yaml)
  if is_removed_only_crd "$crdname"; then
    echo "Skipping removed v1alpha1-only CRD: $crdname"
    continue
  fi
  cat "$crdfile"
  crdshort=${crdfile#*_}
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
