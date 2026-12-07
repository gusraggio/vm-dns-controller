# syntax=docker/dockerfile:1.10

# ---- builder ----
FROM registry.suse.com/bci/golang:1.26 AS builder
ARG MK_HOST_ARCH
ENV ARCH=$MK_HOST_ARCH
ENV GOTOOLCHAIN=auto

# Retry the package install on transient repository errors instead of failing the build.
RUN for i in 1 2 3 4 5; do \
      zypper -n install tar gzip bash git docker less file curl wget && exit 0; \
      echo "zypper install failed (attempt $i of 5), retrying in 20 s"; sleep 20; zypper -n refresh || true; \
    done; exit 1

COPY --from=golangci/golangci-lint:v2.12.2-alpine@sha256:91b27804074a0bacea298707f016911e60cf0cdbc6c7bf5ccacb5f0606d18d60 /usr/bin/golangci-lint /usr/local/bin/golangci-lint

ENV HOME=/go/src/github.com/gusraggio/vm-dns-controller

# ---- base ----
FROM builder AS base
WORKDIR /go/src/github.com/gusraggio/vm-dns-controller
COPY . .

# ---- build ----
FROM base AS build
ARG MK_REPO_ID
RUN --mount=type=cache,target=/go/pkg/mod,id=vm-dns-controller-go-mod-${MK_REPO_ID} \
    --mount=type=cache,target=/go/src/github.com/gusraggio/vm-dns-controller/.cache/go-build,id=vm-dns-controller-go-build-${MK_REPO_ID} \
    ./scripts/build

FROM scratch AS build-output
COPY --from=build /go/src/github.com/gusraggio/vm-dns-controller/bin/ /bin/

# ---- validate ----
FROM base AS validate
ARG MK_REPO_ID
RUN --mount=type=cache,target=/go/pkg/mod,id=vm-dns-controller-go-mod-${MK_REPO_ID} \
    --mount=type=cache,target=/go/src/github.com/gusraggio/vm-dns-controller/.cache/go-build,id=vm-dns-controller-go-build-${MK_REPO_ID} \
    ./scripts/validate

# ---- validate-ci ----
FROM base AS validate-ci
ARG MK_REPO_ID
# pkg/codegen unsets GOPATH, and HOME is the source tree: without this, its module downloads land in
# ./go, where go mod tidy reads them as packages of this module.
ENV GOMODCACHE=/go/pkg/mod
# The build context has no .git: commit the copied tree so that the script sees what generation changes.
RUN git init -q && git add . && git -c user.name=ci -c user.email=ci@example.com commit -q -m validate-ci
RUN --mount=type=cache,target=/go/pkg/mod,id=vm-dns-controller-go-mod-${MK_REPO_ID} \
    --mount=type=cache,target=/go/src/github.com/gusraggio/vm-dns-controller/.cache/go-build,id=vm-dns-controller-go-build-${MK_REPO_ID} \
    ./scripts/validate-ci

# ---- test ----
FROM base AS test
ARG MK_REPO_ID
RUN --mount=type=cache,target=/go/pkg/mod,id=vm-dns-controller-go-mod-${MK_REPO_ID} \
    --mount=type=cache,target=/go/src/github.com/gusraggio/vm-dns-controller/.cache/go-build,id=vm-dns-controller-go-build-${MK_REPO_ID} \
    ./scripts/test

# ---- test-envtest ----
FROM base AS test-envtest
ARG MK_REPO_ID
RUN --mount=type=cache,target=/go/pkg/mod,id=vm-dns-controller-go-mod-${MK_REPO_ID} \
    --mount=type=cache,target=/go/src/github.com/gusraggio/vm-dns-controller/.cache/go-build,id=vm-dns-controller-go-build-${MK_REPO_ID} \
    --mount=type=cache,target=/go/src/github.com/gusraggio/vm-dns-controller/.cache/envtest,id=vm-dns-controller-envtest-${MK_REPO_ID} \
    ./scripts/test-envtest
