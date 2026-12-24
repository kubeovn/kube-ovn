#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

CONTROLLER_GEN_BIN="${CONTROLLER_GEN_BIN:-${GOBIN:-$(go env GOPATH)/bin}/controller-gen}"
CONTROLLER_GEN_VERSION="${CONTROLLER_GEN_VERSION:-v0.20.1}"
if [[ ! -x "$CONTROLLER_GEN_BIN" ]]; then
  GOBIN="$(dirname "$CONTROLLER_GEN_BIN")" go install sigs.k8s.io/controller-tools/cmd/controller-gen@"$CONTROLLER_GEN_VERSION"
fi

GEN_DIR="yamls/gen-v2"
CRD_DIR="charts/kube-ovn-v2/crds"
python - "$GEN_DIR" <<'PY'
from pathlib import Path
import shutil
import sys
path = Path(sys.argv[1])
if path.exists():
    shutil.rmtree(path)
path.mkdir(parents=True)
PY

"$CONTROLLER_GEN_BIN" object:headerFile=hack/boilerplate.go.txt paths=./pkg/apis/kubeovn/v2alpha1
"$CONTROLLER_GEN_BIN" crd:crdVersions=v1 paths=./pkg/apis/kubeovn/v2alpha1 output:crd:artifacts:config="$GEN_DIR"

for resource in networkfabrics networksegments ovnzones routingdomains segmentslices; do
  rm -f "$CRD_DIR/kubeovn.io_${resource}.yaml"
done
while IFS= read -r file; do
  cp "$file" "$CRD_DIR/$(basename "$file")"
done < <(find "$GEN_DIR" -maxdepth 1 -type f -name '*.yaml' | sort)
