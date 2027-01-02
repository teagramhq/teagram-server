# check=skip=SecretsUsedInArgOrEnv
# The matched environment variables are file paths, not secret values.
# Production deploys build from the checked-out source on the server, so the
# pinned bundle generator is the default source. CI passes its already
# generated, license-checked bundle as the `sticker-bundle` build context.
ARG STICKER_BUNDLE_SOURCE=sticker-bundle-generator
FROM mirror.gcr.io/library/node:22-bookworm-slim AS sticker-bundle-generator
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates python3 \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY tools/stickerbundle/ ./tools/stickerbundle/
RUN bash tools/stickerbundle/generate.sh --output /sticker-bundle
FROM ${STICKER_BUNDLE_SOURCE} AS sticker-bundle-source

# Keep the builder image on the same Go patch release as the go.mod directive.
FROM mirror.gcr.io/library/golang:1.27.5 AS build

ARG DEMO_BUILD_GOMAXPROCS
ARG DEMO_BUILD_GOMEMLIMIT
ARG DEMO_BUILD_GOFLAGS

WORKDIR /src

# Dependencies first: this layer survives every source edit.
COPY go.mod go.sum ./
RUN go mod download

# An allowlist rather than `COPY . .` — a file nobody remembered to put in
# .dockerignore still cannot reach a layer. These paths are the whole build
# input; components/ and utils/ hold the shadcn-templ copy-in packages.
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY components/ ./components/
COPY utils/ ./utils/

# The module has no cgo dependency (pgx is pure Go), so a static binary is both
# available and required — the distroless static base has no libc to link to.
RUN if [ -n "$DEMO_BUILD_GOMAXPROCS" ]; then export GOMAXPROCS="$DEMO_BUILD_GOMAXPROCS"; fi; \
    if [ -n "$DEMO_BUILD_GOMEMLIMIT" ]; then export GOMEMLIMIT="$DEMO_BUILD_GOMEMLIMIT"; fi; \
    if [ -n "$DEMO_BUILD_GOFLAGS" ]; then export GOFLAGS="$DEMO_BUILD_GOFLAGS"; fi; \
    CGO_ENABLED=0 go build -o /teagramd ./cmd/teagramd \
    && CGO_ENABLED=0 go build -o /blob-migrate ./cmd/blob-migrate \
    && CGO_ENABLED=0 go build -o /blob-key-rotate ./cmd/blob-key-rotate \
    && CGO_ENABLED=0 go build -o /blob-encrypt-migrate ./cmd/blob-encrypt-migrate \
    && CGO_ENABLED=0 go build -o /blob-inventory ./cmd/blob-inventory \
    && CGO_ENABLED=0 go build -o /photothumb ./cmd/photothumb \
    && CGO_ENABLED=0 go build -o /demo-seed ./cmd/demo-seed \
    && CGO_ENABLED=0 go build -o /mtproto-smoke ./cmd/mtproto-smoke \
    && CGO_ENABLED=0 go build -o /stickerbundle-check ./cmd/stickerbundle-check

# The server writes exactly one file, its RSA identity key, and the final image
# has no shell to mkdir with — so the directory is created here and copied in.
# 0700 and owned by the runtime uid: nothing else in the image is writable.
#
# Staged under /rootfs because `COPY <dir> <dir>` copies a directory's contents
# rather than the directory itself, and this one is empty — so it has no content
# to carry the mode across, and the destination would be created at 0755.
# Copying the staging root instead makes the directory itself content. The
# parents are created in a separate call at 0755 so 0700 cannot leak onto /var
# and /var/lib, which the final image already has.
#
# Uploaded file bodies get their own directory, and a deployment gives it its
# own volume: they are unbounded attacker-supplied bytes, while the key
# directory is the one thing here that has to be backed up and has to stay
# small. Separate mounts keep a disk-full on media from becoming a failure to
# write the identity key.
RUN install -d -m 0755 /rootfs/var /rootfs/var/lib \
    && install -d -m 0700 -o 65532 -g 65532 /rootfs/var/lib/teagramd \
    && install -d -m 0700 -o 65532 -g 65532 /rootfs/var/lib/teagramd-blobs \
    && install -d -m 0700 -o 65532 -g 65532 /rootfs/var/lib/teagramd-erasure-journal

# Keep the production deploy path fail-closed too: it copies the bundle into
# the image only after the server's standalone validator accepts it. This
# separate stage leaves the photothumb runtime probe independent of the bundle.
FROM build AS server-image-build
COPY --from=sticker-bundle-source /sticker-bundle/ /sticker-bundle/
RUN /stickerbundle-check /sticker-bundle

# Build the CI-only probe in its own stage and copy it only into the isolated
# probe target below. It uses only the standard library.
FROM mirror.gcr.io/library/golang:1.27.5 AS photothumb-probe-build
WORKDIR /probe
COPY deploy/photothumb-runtime/probe.go ./probe.go
RUN CGO_ENABLED=0 go build -o /photothumb-runtime-probe ./probe.go

# This target exists only for the isolated, hosted runtime probe. Its config has
# no server defaults or secrets, so the probe can verify the worker's exact
# child environment and file descriptors under the same base image policy.
FROM gcr.io/distroless/static-debian12:nonroot AS photothumb-runtime-probe
COPY --from=build /photothumb /usr/local/bin/photothumb
COPY --from=photothumb-probe-build /photothumb-runtime-probe /usr/local/bin/photothumb-runtime-probe
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/photothumb-runtime-probe"]

# distroless/static: no shell and no package manager, ships CA certificates for
# a TLS Postgres DSN, and already defines the non-root uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot

# root-owned 0755 on purpose: the process must not be able to rewrite the binary
# it is executing.
COPY --from=build /teagramd /usr/local/bin/teagramd
COPY --from=build /blob-migrate /usr/local/bin/blob-migrate
COPY --from=build /blob-key-rotate /usr/local/bin/blob-key-rotate
COPY --from=build /blob-encrypt-migrate /usr/local/bin/blob-encrypt-migrate
COPY --from=build /blob-inventory /usr/local/bin/blob-inventory
COPY --from=build /photothumb /usr/local/bin/photothumb
COPY --from=build /demo-seed /usr/local/bin/demo-seed
COPY --from=build /mtproto-smoke /usr/local/bin/mtproto-smoke
COPY --from=server-image-build /sticker-bundle/ /usr/share/teagram/sticker-bundle/

# No --chown: a stage-to-stage copy preserves the ownership set above, and
# forcing one here would hand /var and /var/lib to the runtime user too.
COPY --from=build /rootfs/ /

# A path, not a secret. Without it the key would default to the working
# directory and land in the container's writable layer, giving a fresh server
# identity on every run and putting a live private key into anything that
# snapshots the container. Mount a volume here so the identity survives restarts.
ENV TG_RSA_KEY_PATH=/var/lib/teagramd/server_key.pem

# Also a path, not a secret. The config default is relative, which is right for
# a run from a source checkout and wrong here: this image runs read-only, so a
# relative directory cannot be created and the server refuses to start. Mount a
# volume here — a separate one from the key volume.
ENV TG_BLOB_DIR=/var/lib/teagramd-blobs

# The erasure journal must not be restored along with what it guards. The config
# default is beside the RSA key, which is on a volume that gets backed up. Mount
# a volume here, separate from the key volume and left out of restores.
ENV TG_ERASURE_JOURNAL_DIR=/var/lib/teagramd-erasure-journal

# The generated sticker catalogue is read-only image content and is validated
# by the server again at startup.
ENV TG_STICKER_CATALOG_BUNDLE=/usr/share/teagram/sticker-bundle

# TG_POSTGRES_DSN and TG_AUTHKEY_ENC_KEY are deliberately absent: both are
# secrets, both are injected at run time, and startup fails loudly without them.
# Do not add a default for either, not even a placeholder.

USER 65532:65532
EXPOSE 2443
ENTRYPOINT ["/usr/local/bin/teagramd"]

ARG TEAGRAMD_SOURCE_REVISION
LABEL org.opencontainers.image.revision="${TEAGRAMD_SOURCE_REVISION}" \
      org.opencontainers.image.source="https://github.com/teagramhq/teagram-server" \
      com.teagram.demo.activity-lock="container-activity.lock"
