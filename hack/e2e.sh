#!/usr/bin/env bash
# Runs the e2e suite against a throwaway kind cluster.
#
# Every kubectl/go call gets the kind cluster's own kubeconfig file, so the
# suite never reads or changes the contexts in ~/.kube/config.
set -euo pipefail

: "${KIND:=kind}"
: "${HELM:=helm}"
: "${KUBECTL:=kubectl}"
: "${IMG:=ratelimit-autopilot:dev}"
: "${MOCK_IMG:=ratelimit-autopilot-mockmetrics:dev}"
CLUSTER=ratelimit-autopilot-e2e
ROOT=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$ROOT/.e2e"
export KUBECONFIG="$ROOT/.e2e/kubeconfig"

if ! "$KIND" get clusters | grep -qx "$CLUSTER"; then
  "$KIND" create cluster --name "$CLUSTER" --config "$ROOT/test/e2e/kind.yaml" --kubeconfig "$KUBECONFIG" --wait 120s
else
  "$KIND" export kubeconfig --name "$CLUSTER" --kubeconfig "$KUBECONFIG"
fi

if [[ "$("$KUBECTL" config current-context)" != "kind-$CLUSTER" ]]; then
  echo "refusing to continue: current context is not kind-$CLUSTER" >&2
  exit 1
fi

"$KIND" load docker-image --name "$CLUSTER" "$IMG" "$MOCK_IMG"

CHART="$ROOT/charts/ratelimit-autopilot"
# helm only creates CRDs on first install, so apply them every run to pick up
# schema changes on a reused cluster.
"$KUBECTL" apply --server-side -f "$CHART/crds/"
"$HELM" upgrade --install ratelimit-autopilot "$CHART" \
  --kubeconfig "$KUBECONFIG" \
  --namespace ratelimit-autopilot-system --create-namespace \
  --set image.repository="${IMG%:*}" \
  --set image.tag="${IMG##*:}" \
  --set datadog.cacheTTL=5s \
  --wait --timeout 180s
"$KUBECTL" apply -f "$ROOT/test/e2e/manifests/deps.yaml"
# Pick up a rebuilt :dev image when the cluster is reused.
"$KUBECTL" -n ratelimit-autopilot-system rollout restart deployment/ratelimit-autopilot
"$KUBECTL" -n e2e rollout restart deployment/mockmetrics
"$KUBECTL" -n ratelimit-autopilot-system rollout status deployment/ratelimit-autopilot --timeout=180s
"$KUBECTL" -n e2e rollout status deployment/redis --timeout=180s
"$KUBECTL" -n e2e rollout status deployment/mockmetrics --timeout=180s
# ratelimit is not waited for here: the suite publishes its first config and
# polls /json until it answers.

cd "$ROOT"
status=0
go test -tags e2e -count=1 -v -timeout 15m ./test/e2e/... || status=$?
if [[ $status -ne 0 ]]; then
  echo "--- diagnostics ---"
  "$KUBECTL" get ratelimitconfigs.ratelimit-autopilot.mugioka.github.io -A -o yaml || true
  "$KUBECTL" -n ratelimit-autopilot-system logs deployment/ratelimit-autopilot --all-containers --tail=200 || true
  "$KUBECTL" -n e2e logs deployment/ratelimit --tail=200 || true
fi
exit $status
