# syntax=docker/dockerfile:1.25.0

# The binary is static (CGO_ENABLED=0), so the smallest BCI is enough.
FROM registry.suse.com/bci/bci-busybox:16.1

# version and ref.name replace the base image's values, which would otherwise show through.
ARG VERSION=dev
LABEL org.opencontainers.image.title="harvester-vm-dns-controller" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.ref.name="${VERSION}" \
      org.opencontainers.image.description="Publishes a DNS name for each opted-in Harvester VM through ExternalDNS" \
      org.opencontainers.image.source="https://github.com/gusraggio/vm-dns-controller" \
      org.opencontainers.image.url="https://github.com/gusraggio/vm-dns-controller" \
      org.opencontainers.image.licenses="Apache-2.0"

# No RUN step, so both platforms build without emulation. Only amd64 and arm64
# binaries exist: any other platform fails on this COPY.
ARG TARGETARCH
COPY --from=bin vm-dns-controller-${TARGETARCH} /usr/bin/vm-dns-controller

# The same non-root user as the chart's runAsUser, for runs outside the chart.
USER 65532:65532

ENTRYPOINT [ "vm-dns-controller" ]
