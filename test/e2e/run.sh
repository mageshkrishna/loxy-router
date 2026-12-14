#!/usr/bin/env bash
# End-to-end test on a local kind cluster, no GPU needed:
#
#   client -> agentgateway -> LoxyRouter (endpoint picker, Helm chart) -> 3 fake vLLM pods
#
# Usage:  test/e2e/run.sh            # memory state, 1 replica
#         test/e2e/run.sh redis      # 3 replicas sharing state through Redis
# Needs:  docker, kind, kubectl, helm, go, python3
set -euo pipefail
cd "$(dirname "$0")/../.."

MODE="${1:-memory}"
CLUSTER=loxy-e2e
CTX="kind-$CLUSTER"
K="kubectl --context $CTX"
TAG="e2e-$(date +%s)"

step() { printf '\n==> %s\n' "$*"; }

if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  step "Creating kind cluster $CLUSTER"
  kind create cluster --name "$CLUSTER" --wait 120s
fi

step "Gateway API v1.7.0 + Inference Extension v1.6.2 CRDs"
$K apply --server-side -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.0/standard-install.yaml >/dev/null
$K apply -f https://github.com/kubernetes-sigs/gateway-api-inference-extension/releases/download/v1.6.2/manifests.yaml >/dev/null

step "agentgateway v1.8.1 with Inference Extension support"
helm --kube-context "$CTX" upgrade -i --create-namespace -n agentgateway-system --version v1.8.1 \
  agentgateway-crds oci://cr.agentgateway.dev/charts/agentgateway-crds >/dev/null
helm --kube-context "$CTX" upgrade -i -n agentgateway-system --version v1.8.1 \
  --set inferenceExtension.enabled=true agentgateway oci://cr.agentgateway.dev/charts/agentgateway --wait >/dev/null

step "Building LoxyRouter image loxy-router:$TAG"
CGO_ENABLED=0 GOOS=linux go build -ldflags "-s -w -X main.version=e2e" -o test/e2e/loxy-router .
docker build -q -t "loxy-router:$TAG" test/e2e >/dev/null
kind load docker-image "loxy-router:$TAG" --name "$CLUSTER" >/dev/null

step "Fake vLLM pods + Gateway"
$K apply -f test/e2e/sim.yaml -f test/e2e/gateway.yaml >/dev/null
$K rollout status deploy/vllm-sim --timeout=180s >/dev/null

step "Installing LoxyRouter with its Helm chart ($MODE)"
EXTRA=()
if [[ "$MODE" == redis ]]; then
  EXTRA=(--set replicaCount=3 --set state.backend=redis --set redis.deploy=true)
fi
helm --kube-context "$CTX" uninstall loxy --wait >/dev/null 2>&1 || true
helm --kube-context "$CTX" install loxy charts/loxy-router -f test/e2e/values.yaml \
  --set image.tag="$TAG" "${EXTRA[@]}" --wait --timeout 4m >/dev/null
$K wait --for=condition=ready pod -l gateway.networking.k8s.io/gateway-name=inference-gateway --timeout=180s >/dev/null

step "Port-forwarding the gateway to localhost:18080"
$K port-forward svc/inference-gateway 18080:80 >/dev/null 2>&1 &
PF=$!
trap 'kill $PF 2>/dev/null || true' EXIT
sleep 8

step "Scenarios"
SCEN=(prefix spread conversation failure failure failure)
[[ "$MODE" == redis ]] && SCEN+=(replicas router redis prefix)
python3 test/e2e/scenarios.py "${SCEN[@]}"

echo
echo "Cluster left running. Delete it with: kind delete cluster --name $CLUSTER"
