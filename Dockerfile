FROM golang:1.27.5-trixie AS go-build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY api api
COPY cmd cmd
COPY internal internal
RUN CGO_ENABLED=0 go build -trimpath -o /out/ ./cmd/...

FROM debian:trixie-slim AS ovn-build
ARG OVN_VERSION=26.09.0
ARG JOBS=4
RUN apt-get update && apt-get install -y --no-install-recommends \
    autoconf automake build-essential ca-certificates git libcap-ng-dev \
    libtool pkg-config python3 python3-setuptools python3-sphinx
WORKDIR /src
RUN git clone --depth 1 --branch v${OVN_VERSION} --recurse-submodules \
    https://github.com/ovn-org/ovn.git ovn
WORKDIR /src/ovn/ovs
RUN ./boot.sh && ./configure --disable-ssl --prefix=/usr && make -j${JOBS}
WORKDIR /src/ovn
RUN ./boot.sh && ./configure --disable-ssl --prefix=/usr && make -j${JOBS}
RUN install -D -t /out/bin ovs/ovsdb/ovsdb-server ovs/ovsdb/ovsdb-client \
      ovs/ovsdb/ovsdb-tool ovs/utilities/ovs-vsctl ovs/vswitchd/ovs-vswitchd \
      ovs/utilities/ovs-appctl ovs/utilities/ovs-ofctl utilities/ovn-nbctl \
      utilities/ovn-sbctl controller/ovn-controller northd/ovn-northd && \
    install -D -m644 -t /out/share/openvswitch ovs/vswitchd/vswitch.ovsschema && \
    install -D -m644 -t /out/share/ovn ovn-nb.ovsschema ovn-sb.ovsschema

COPY Makefile /src/Makefile
RUN PATH="/src/ovn/ovs/ovsdb:$PATH" make -f /src/Makefile db-templates \
    OUT=/out/share/fabric OVS_SCHEMA_DIR=ovs/vswitchd OVN_SCHEMA_DIR=. && \
    chmod 644 /out/share/fabric/templates/*.db

FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates iproute2 libcap-ng0 nftables && rm -rf /var/lib/apt/lists/*
COPY --from=ovn-build /out/ /usr/
COPY --from=go-build /out/ /
USER 65532:65532
ENTRYPOINT ["/fabric"]
