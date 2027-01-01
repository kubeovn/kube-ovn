IMAGE ?= kubeovn/fabric:v2alpha1
OUT ?= bin
.PHONY: build test test-e2e test-evpn test-api test-ovn test-nft db-templates image lint
build:
	CGO_ENABLED=0 go build -trimpath -o $(OUT)/ ./cmd/...

test:
	go test ./...

test-e2e:
	bash test/e2e.sh "$(IMAGE)"

test-api: build
	go test -c -o $(OUT)/control.test ./internal/control
	unshare -Urn bash test/control-plane.sh $(OUT)

test-evpn:
	go test -c -o $(OUT)/routing.test ./internal/routing
	FABRIC_EVPN_TEST=1 unshare -Urn $(OUT)/routing.test -test.v -test.run '^TestEVPNForwarding$$'

test-nft:
	go test -c -o $(OUT)/egress.test ./internal/egress
	FABRIC_NFT_TEST=1 unshare -Urn $(OUT)/egress.test -test.v -test.run '^TestNetlink(Transaction|SNAT)$$'

db-templates:
	mkdir -p "$(OUT)/templates"
	rm -f "$(OUT)/templates/ovs.db" "$(OUT)/templates/nb.db" "$(OUT)/templates/sb.db"
	ovsdb-tool create "$(OUT)/templates/ovs.db" "$(OVS_SCHEMA_DIR)/vswitch.ovsschema"
	ovsdb-tool create "$(OUT)/templates/nb.db" "$(OVN_SCHEMA_DIR)/ovn-nb.ovsschema"
	ovsdb-tool create "$(OUT)/templates/sb.db" "$(OVN_SCHEMA_DIR)/ovn-sb.ovsschema"

test-ovn: db-templates
	go test -c -o $(OUT)/db.test ./internal/db
	FABRIC_OVN_TEST=1 FABRIC_DB_TEMPLATES=$(abspath $(OUT))/templates unshare -Urn $(OUT)/db.test -test.v -test.run '^TestSwitch$$'
	go test -c -o $(OUT)/ovn.test ./internal/ovn
	FABRIC_OVN_TEST=1 FABRIC_DB_TEMPLATES=$(abspath $(OUT))/templates unshare -Urn $(OUT)/ovn.test -test.v -test.run '^TestNorthbound$$'

lint:
	go vet ./...
	helm lint charts/fabric --kube-version 1.37.0
	helm lint charts/fabric --kube-version 1.37.0 --set bgp.backend=gobgp --set clusterNetworkPolicy=true

image:
	docker build -t $(IMAGE) .
