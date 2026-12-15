# The reference sandbox image: the contract server on Alpine, whose busybox
# userland is the shell /execute runs commands through. Language sandboxes layer
# the same binary into a runtime image — see the README.
#
# Bases are pinned by digest: an image that runs untrusted code should never
# change underfoot on a rebuild.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /sandbox .

FROM alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
RUN adduser -D -H -u 10001 sandbox && mkdir -p /workspace && chown sandbox /workspace
COPY --from=build /sandbox /usr/local/bin/sandbox

ENV SANDBOX_WORKSPACE=/workspace \
    SANDBOX_PORT=3000 \
    SANDBOX_SHELL=/bin/sh

EXPOSE 3000
USER sandbox
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/sandbox"]
