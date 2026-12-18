# Image for either implementation. The binary is built outside (implementations/<impl>/build.sh, or the release
# workflow) and passed in the build context as bin/promoter-<TARGETOS>-<TARGETARCH>:
#
#   implementations/go/build.sh && mkdir -p build/bin && cp implementations/go/bin/promoter build/bin/promoter-linux-amd64
#   docker build -f build/Dockerfile build
#
# Binaries linked against glibc must not need a newer glibc than the base image's (2.41); the workflows build on
# ubuntu-24.04 (glibc 2.39). The Go binary is static (CGO_ENABLED=0).
FROM debian:13.8-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

# git is the only program the controllers run. tini reaps the git processes they leave behind.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates git tini \
    && apt-get clean && rm -rf /var/lib/apt/lists/*

ARG TARGETOS=linux
ARG TARGETARCH=amd64
COPY bin/promoter-${TARGETOS}-${TARGETARCH} /usr/local/bin/promoter
COPY entrypoint.sh /usr/local/bin/promoter-entrypoint
ENV HOME=/tmp
USER 65532:65532
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/promoter-entrypoint"]
