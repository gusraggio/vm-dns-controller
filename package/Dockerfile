# syntax=docker/dockerfile:1.25.0

FROM registry.suse.com/bci/bci-base:16.1

RUN zypper -n rm container-suseconnect

ARG TARGETPLATFORM

RUN if [ "$TARGETPLATFORM" != "linux/amd64" ] && [ "$TARGETPLATFORM" != "linux/arm64" ]; then \
    echo "Error: Unsupported TARGETPLATFORM: $TARGETPLATFORM" && \
    exit 1; \
    fi

ENV ARCH=${TARGETPLATFORM#linux/}

COPY --from=bin vm-dns-controller-${ARCH} /usr/bin/vm-dns-controller

# The same non-root user as the chart's runAsUser, for runs outside the chart.
USER 65532:65532

ENTRYPOINT [ "vm-dns-controller" ]
