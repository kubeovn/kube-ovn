IMAGE ?= kubeovn/fabric:v2alpha1
OUT ?= bin
.PHONY: build test test-api test-ovn image lint
build:
	CGO_ENABLED=0 go build -trimpath -o $(OUT)/ ./cmd/...

test:
	go test ./...

test-api: build
	go test -c -o $(OUT)/control.test ./internal/control
	unshare -Urn bash test/control-plane.sh $(OUT)

test-ovn:
	go test -c -o $(OUT)/db.test ./internal/db
	FABRIC_OVN_TEST=1 unshare -Urn $(OUT)/db.test -test.v -test.run '^TestSwitch$$'
	go test -c -o $(OUT)/ovn.test ./internal/ovn
	FABRIC_OVN_TEST=1 unshare -Urn $(OUT)/ovn.test -test.v -test.run '^TestNorthbound$$'

lint:
	go vet ./...
	helm lint charts/fabric --kube-version 1.37.0
	helm lint charts/fabric --kube-version 1.37.0 --set bgp.backend=gobgp --set clusterNetworkPolicy=true

image:
	docker build -t $(IMAGE) .
