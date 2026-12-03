#!/usr/bin/env bash
# Smoke test: deploy OMC xKS overlay on Kind and verify controller/webhook and API readiness.
# Webhook TLS follows the KServe odh-xks pattern (cert-manager Certificate + inject-ca-from).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
CLUSTER_NAME="${CLUSTER_NAME:-odh-model-controller-xks}"
IMAGE="${IMAGE:-odh-model-controller:xks-smoke}"
SERVER_IMAGE="${SERVER_IMAGE:-}"
NAMESPACE="${NAMESPACE:-opendatahub}"
KIND_CONFIG="${KIND_CONFIG:-${ROOT}/test/config/kind-xks-config.yaml}"
CERT_MANAGER_VERSION="${CERT_MANAGER_VERSION:-v1.16.0}"
KEEP_CLUSTER="${KEEP_CLUSTER:-false}"
SKIP_BUILD="${SKIP_BUILD:-false}"

log() { printf '==> %s\n' "$*"; }
fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

assert_deployment_image() {
  local deployment="$1" container="$2" expected="$3" actual
  actual="$(kubectl -n "${NAMESPACE}" get deployment "${deployment}" \
    -o jsonpath="{.spec.template.spec.containers[?(@.name==\"${container}\")].image}")"
  [[ "${actual}" == "${expected}" ]] \
    || fail "deployment/${deployment} container ${container} uses '${actual}', expected '${expected}'"
}

assert_pod_images() {
  local deployment="$1" expected="$2" selector images image
  selector="$(kubectl -n "${NAMESPACE}" get deployment "${deployment}" \
    -o go-template='{{range $k,$v := .spec.selector.matchLabels}}{{$k}}={{$v}},{{end}}')"
  selector="${selector%,}"
  [[ -n "${selector}" ]] || fail "deployment/${deployment} has no label selector"
  images="$(kubectl -n "${NAMESPACE}" get pods -l "${selector}" \
    -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{range .spec.containers}}{{.image}}{{"\n"}}{{end}}{{end}}{{end}}')"
  [[ -n "${images}" ]] || fail "no running pods match deployment/${deployment} selector '${selector}'"
  while IFS= read -r image; do
    [[ -z "${image}" ]] && continue
    [[ "${image}" == "${expected}" ]] \
      || fail "pod for deployment/${deployment} uses '${image}', expected '${expected}'"
  done <<< "${images}"
}

need() { command -v "$1" >/dev/null 2>&1 || fail "$1 is required"; }
need kind
need docker
need kubectl

if [[ "${SKIP_BUILD}" == "true" ]]; then
  docker image inspect "${IMAGE}" >/dev/null 2>&1 \
    || fail "prebuilt controller image ${IMAGE} does not exist (set SKIP_BUILD=false to build it)"
  if [[ -n "${SERVER_IMAGE}" ]]; then
    docker image inspect "${SERVER_IMAGE}" >/dev/null 2>&1 \
      || fail "prebuilt model-serving-api image ${SERVER_IMAGE} does not exist (set SKIP_BUILD=false to build it)"
  fi
fi

if [[ "${KEEP_CLUSTER}" != "true" ]]; then
  trap 'kind delete cluster --name "${CLUSTER_NAME}" >/dev/null 2>&1 || true' EXIT
fi

log "Creating single-node Kind cluster ${CLUSTER_NAME}"
kind delete cluster --name "${CLUSTER_NAME}" >/dev/null 2>&1 || true
kind create cluster --name "${CLUSTER_NAME}" --config "${KIND_CONFIG}"
kubectl wait --for=condition=Ready nodes --all --timeout=180s

if [[ "${SKIP_BUILD}" == "true" ]]; then
  log "Using prebuilt controller image ${IMAGE}"
else
  log "Building controller image ${IMAGE}"
  docker build -t "${IMAGE}" -f "${ROOT}/Containerfile" "${ROOT}"
fi

if [[ -n "${SERVER_IMAGE}" ]]; then
  if [[ "${SKIP_BUILD}" == "true" ]]; then
    log "Using prebuilt model-serving-api image ${SERVER_IMAGE}"
  else
    log "Building model-serving-api image ${SERVER_IMAGE}"
    docker build -t "${SERVER_IMAGE}" -f "${ROOT}/Containerfile.server" "${ROOT}"
  fi
fi

log "Loading image into Kind"
kind load docker-image "${IMAGE}" --name "${CLUSTER_NAME}"
if [[ -n "${SERVER_IMAGE}" ]]; then
  kind load docker-image "${SERVER_IMAGE}" --name "${CLUSTER_NAME}"
fi

log "Installing cert-manager ${CERT_MANAGER_VERSION}"
kubectl create namespace cert-manager --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml"
kubectl wait --for=condition=Available deployment/cert-manager-webhook \
  -n cert-manager --timeout=300s
# Give the webhook a moment after the Deployment reports Available.
sleep 5

log "Bootstrapping OpenDataHub CA ClusterIssuer (Kind PKI)"
kubectl apply -k "${ROOT}/test/config/kind-xks-cert-manager"
kubectl wait --for=condition=Ready clusterissuer/opendatahub-selfsigned-issuer --timeout=60s
kubectl wait --for=condition=Ready certificate/opendatahub-ca -n cert-manager --timeout=120s
kubectl wait --for=condition=Ready clusterissuer/opendatahub-ca-issuer --timeout=60s

log "Installing minimal KServe CRDs"
kubectl apply --server-side -f "${ROOT}/test/crds/serving.kserve.io_llminferenceservices.yaml"

log "Ensuring target namespace exists"
kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -

log "Rendering and applying xKS overlay"
kubectl kustomize "${ROOT}/config/overlays/xks" \
  | sed 's|imagePullPolicy: Always|imagePullPolicy: IfNotPresent|' \
  | kubectl apply -f -

log "Replacing the controller image via its Deployment and container names"
kubectl -n "${NAMESPACE}" set image deployment/odh-model-controller "manager=${IMAGE}"
assert_deployment_image odh-model-controller manager "${IMAGE}"

if [[ -n "${SERVER_IMAGE}" ]]; then
  log "Replacing the model-serving-api via its Deployment and container names"
  server_container="$(kubectl -n "${NAMESPACE}" get deployment model-serving-api \
    -o jsonpath='{.spec.template.spec.containers[?(@.name=="server")].name}')"
  [[ -n "${server_container}" ]] || fail "deployment/model-serving-api has no server container"
  kubectl -n "${NAMESPACE}" set image deployment/model-serving-api \
    "${server_container}=${SERVER_IMAGE}"
  assert_deployment_image model-serving-api "${server_container}" "${SERVER_IMAGE}"
fi

kubectl patch deployment odh-model-controller -n "${NAMESPACE}" --type=json -p='[
  {"op":"replace","path":"/spec/template/spec/containers/0/args","value":["--health-probe-bind-address=:8081"]},
  {"op":"replace","path":"/spec/template/spec/containers/0/livenessProbe/initialDelaySeconds","value":30},
  {"op":"replace","path":"/spec/template/spec/containers/0/readinessProbe/initialDelaySeconds","value":15}
]'

log "Waiting for webhook Certificate to be Ready"
kubectl wait --for=condition=Ready \
  certificate/odh-model-controller-webhook \
  -n "${NAMESPACE}" --timeout=120s

log "Waiting for model-serving-api Certificate to be Ready"
kubectl wait --for=condition=Ready \
  certificate/model-serving-api \
  -n "${NAMESPACE}" --timeout=120s

log "Waiting for model-serving-api deployment"
kubectl -n "${NAMESPACE}" rollout status deployment/model-serving-api --timeout=180s
if [[ -n "${SERVER_IMAGE}" ]]; then
  assert_pod_images model-serving-api "${SERVER_IMAGE}"
fi

log "Waiting for cert-manager to inject webhook CA bundle"
deadline=$((SECONDS + 120))
while true; do
  ca_bundle="$(kubectl get mutatingwebhookconfiguration mutating.odh-model-controller.opendatahub.io \
    -o jsonpath='{.webhooks[0].clientConfig.caBundle}' 2>/dev/null || true)"
  if [[ -n "${ca_bundle}" ]]; then
    break
  fi
  if (( SECONDS >= deadline )); then
    fail "timed out waiting for cert-manager CA injection on MutatingWebhookConfiguration"
  fi
  sleep 2
done

log "Waiting for controller deployment"
kubectl -n "${NAMESPACE}" rollout status deployment/odh-model-controller --timeout=180s
assert_pod_images odh-model-controller "${IMAGE}"

log "Checking controller logs for xKS mode"
CONTROLLER_LOGS="$(kubectl -n "${NAMESPACE}" logs deployment/odh-model-controller -c manager --tail=200 2>/dev/null || true)"
echo "${CONTROLLER_LOGS}" | grep -q 'xKS mode enabled' \
  || fail "controller did not log xKS mode enabled"

WEBHOOK_COUNT="$(kubectl get mutatingwebhookconfiguration mutating.odh-model-controller.opendatahub.io -o jsonpath='{.webhooks[*].name}' | wc -w)"
[[ "${WEBHOOK_COUNT}" -eq 2 ]] || fail "expected 2 mutating webhooks, got ${WEBHOOK_COUNT}"

ANNOTATION="$(kubectl get mutatingwebhookconfiguration mutating.odh-model-controller.opendatahub.io \
  -o jsonpath='{.metadata.annotations.cert-manager\.io/inject-ca-from}')"
[[ "${ANNOTATION}" == "${NAMESPACE}/odh-model-controller-webhook" ]] \
  || fail "expected cert-manager.io/inject-ca-from=${NAMESPACE}/odh-model-controller-webhook, got '${ANNOTATION}'"

# cert-manager installs its own ValidatingWebhookConfiguration; only OMC's must be absent.
if kubectl get validatingwebhookconfiguration validating.odh-model-controller.opendatahub.io >/dev/null 2>&1; then
  fail "expected no OMC validating webhook on xKS"
fi

expect_admission_denied() {
  local description="$1"
  local tmp out rc=0
  tmp="$(mktemp)"
  cat >"${tmp}"
  out="$(kubectl apply -f "${tmp}" 2>&1)" || rc=$?
  rm -f "${tmp}"
  if [[ "${rc}" -eq 0 ]]; then
    fail "expected ${description} to be rejected by webhook, but apply succeeded"
  fi
  printf '==> Rejected as expected (%s): %s\n' "${description}" "${out}"
}

log "Negative test: ConnectionsAPI rejects missing connection Secret"
expect_admission_denied "ConnectionsAPI missing connection" <<EOF
apiVersion: serving.kserve.io/v1alpha2
kind: LLMInferenceService
metadata:
  name: xks-smoke-llmisvc-bad-connection
  namespace: ${NAMESPACE}
  annotations:
    opendatahub.io/connections: dummy
spec:
  model:
    name: test-model
    uri: s3://test-bucket/test-model
EOF

log "Negative test: HardwareProfile rejects missing HardwareProfile"
expect_admission_denied "HardwareProfile missing profile" <<EOF
apiVersion: serving.kserve.io/v1alpha2
kind: LLMInferenceService
metadata:
  name: xks-smoke-llmisvc-bad-hwp
  namespace: ${NAMESPACE}
  annotations:
    opendatahub.io/hardware-profile-name: dummy
spec:
  model:
    name: test-model
    uri: s3://test-bucket/test-model
EOF

log "Creating LLMInferenceService to verify mutating admission path"
cat <<EOF | kubectl apply -f -
apiVersion: serving.kserve.io/v1alpha2
kind: LLMInferenceService
metadata:
  name: xks-smoke-llmisvc
  namespace: ${NAMESPACE}
spec:
  model:
    name: test-model
    uri: s3://test-bucket/test-model
EOF

kubectl -n "${NAMESPACE}" get llminferenceservice xks-smoke-llmisvc >/dev/null 2>&1 \
  || fail "LLMInferenceService was not created; webhook admission may have failed"

# Negative cases must not have been admitted.
if kubectl -n "${NAMESPACE}" get llminferenceservice xks-smoke-llmisvc-bad-connection >/dev/null 2>&1; then
  fail "ConnectionsAPI negative test resource was created; webhook did not reject"
fi
if kubectl -n "${NAMESPACE}" get llminferenceservice xks-smoke-llmisvc-bad-hwp >/dev/null 2>&1; then
  fail "HardwareProfile negative test resource was created; webhook did not reject"
fi

log "xKS Kind smoke test passed"
