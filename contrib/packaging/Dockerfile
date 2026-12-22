# Copyright 2026 Trevin Tindall (T-Crypt)
# SPDX-License-Identifier: Apache-2.0

# The berth image: a release binary on Debian. The NVIDIA Container Toolkit
# mounts the host's nvidia-smi into the container, and nvidia-smi links glibc,
# so scratch and Alpine cannot run it. The one RUN step runs on the build
# machine's architecture, so arm64 builds without emulation.
#
#   docker build -f contrib/packaging/Dockerfile --build-context dist=DIST -t berth .
#
# DIST holds berth-linux-amd64 and berth-linux-arm64. docs/install.md says how
# to run the image and what does not work in it.
FROM --platform=$BUILDPLATFORM debian:13-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS certs
RUN apt-get update && apt-get install --yes --no-install-recommends ca-certificates

FROM debian:13-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979

LABEL org.opencontainers.image.source="https://github.com/T-Crypt/berth" \
      org.opencontainers.image.documentation="https://t-crypt.github.io/berth/install/" \
      org.opencontainers.image.description="VRAM leasing service for local GPUs" \
      org.opencontainers.image.licenses="Apache-2.0"

ARG TARGETARCH
COPY --from=dist --chmod=755 berth-linux-${TARGETARCH} /usr/bin/berth
# The harbor's update check and HTTPS webhooks need the root certificates.
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY LICENSE NOTICE THIRD_PARTY_NOTICES /usr/share/licenses/berth/

# Mount points: /run/berth for the socket, /var/lib/berth for the state, and
# /etc/berth for berth.toml.
ENV BERTH_SOCKET=/run/berth/berth.sock \
    BERTH_CONFIG=/etc/berth/berth.toml \
    XDG_STATE_HOME=/var/lib

# Only the socket's owner may connect, so run the container with --user as the
# user who runs the engines. This is the first user's ID on most distributions.
USER 1000:1000

ENTRYPOINT ["berth"]
CMD ["daemon"]
