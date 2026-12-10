# Build the manager binary
FROM --platform=$BUILDPLATFORM golang:1.27.3-alpine@sha256:fa3d596898d9f126af7c01d14ee7597bab3f39cccf392ef36b69fe77cd681f18 AS builder
# buildx sets TARGETOS/TARGETARCH per platform; OS/ARCH (from the Makefile) override them
ARG TARGETOS
ARG TARGETARCH
ARG OS=${TARGETOS}
ARG ARCH=${TARGETARCH}

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# The manifests of the SDK module the root go.mod replaces with a local path
COPY credential-providers/go.mod credential-providers/go.mod
COPY credential-providers/go.sum credential-providers/go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy the go source
COPY cmd/ cmd/
COPY pkg/ pkg/
COPY hack/ hack/
COPY credential-providers/ credential-providers/

ARG API_GROUP_NAME=cluster.core.oam.dev

# Build
RUN CGO_ENABLED=0 \
    GOOS=${OS} \
    GOARCH=${ARCH} \
    go build \
        -ldflags="-X 'github.com/oam-dev/cluster-gateway/pkg/config.MetaApiGroupName=${API_GROUP_NAME}'" \
        -o apiserver \
        cmd/apiserver/main.go

RUN CGO_ENABLED=0 \
    GOOS=${OS} \
    GOARCH=${ARCH} \
    go build \
        -o patch \
        hack/patch/main.go

# Pinned by digest: the runtime's CA bundle is what the gateway trusts when it connects to managed
# clusters, so a rebuild mustn't pick up whatever alpine:3 is that day. 3.24.4,
# ca-certificates-bundle 20261020-r0 (the eMudhra CA fix).
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

WORKDIR /
COPY --from=builder /workspace/apiserver /
COPY --from=builder /workspace/patch /

ENTRYPOINT ["/apiserver"]
