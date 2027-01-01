#!/bin/bash
# Runs the e2e tests in a new kind cluster, e2e-kind.
set -euo pipefail
cd "$(dirname "$0")"

# The tests use the current context of the kubeconfig. Do not use the one of the caller, which can be a real cluster.
export KUBECONFIG="$HOME/.kube/e2e-kind.config"
export IMG_E2E=koperator_e2e_test:latest
CLOUD_PROVIDER_KIND_VERSION=v0.12.0 # renovate: datasource=go depName=sigs.k8s.io/cloud-provider-kind

# Into bin/ of the project, so that an older one of the caller is not used.
GOBIN="$PWD/bin" go install "sigs.k8s.io/cloud-provider-kind@$CLOUD_PROVIDER_KIND_VERSION"

# cloud-provider-kind gives the LoadBalancer Services their addresses, and needs root. Ask for the password now: a
# program in the background cannot.
sudo -v

kind delete clusters e2e-kind
kind create cluster --config=tests/e2e/platforms/kind/kind_config.yaml --name=e2e-kind
kubectl label node e2e-kind-control-plane node.kubernetes.io/exclude-from-external-load-balancers-
docker build . -t "$IMG_E2E"
kind load docker-image "$IMG_E2E" --name e2e-kind

sudo "$PWD/bin/cloud-provider-kind" &
trap 'kill $! 2>/dev/null || true' EXIT

make test-e2e
