# syntax=docker/dockerfile:1.7
#
# Built by deploy/docker-compose.yml with context = this directory.
# Cache mounts keep the module download and build cache across rebuilds, so a
# redeploy after a small code change compiles in seconds instead of minutes.
ARG GO_IMAGE=golang:1.26-alpine
ARG RUNTIME_IMAGE=alpine:3.20
FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/api ./ && \
    CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/seed ./cmd/seed && \
    CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/migrate ./cmd/migrate && \
    CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/ta-accounts ./cmd/ta-accounts && \
    CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/alert-mailer ./cmd/alert-mailer && \
    CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/support-check ./cmd/support-check && \
    CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/pdf-check ./cmd/pdf-check

FROM ${RUNTIME_IMAGE}
RUN apk add --no-cache ca-certificates tzdata
ENV TZ=Asia/Bangkok
WORKDIR /app
COPY --from=build /out/api /app/api
COPY --from=build /out/seed /app/seed
COPY --from=build /out/migrate /app/migrate
COPY --from=build /out/ta-accounts /app/ta-accounts
COPY --from=build /out/alert-mailer /app/alert-mailer
COPY --from=build /out/support-check /app/support-check
COPY --chown=nobody:nobody migrations /app/migrations
COPY assets /app/assets
# Git does not track read permissions. A VM checkout created with umask 077
# supplies root-only fonts/templates to COPY, which nobody cannot read.
# Normalize only public image assets; keep host files and runtime data intact.
RUN find /app/assets -type d -exec chmod 0755 {} + && \
    find /app/assets -type f -exec chmod 0644 {} +
# UPLOAD_DIR in compose points here; the named volume inherits this ownership
# on first creation. Nothing under /app is writable at runtime on purpose.
RUN mkdir -p /data/uploads && chown -R nobody:nobody /data
USER nobody
# Exercise the actual PDF renderer as the runtime user, not root. The checker
# binary is mounted for this build step only and is absent from the image.
RUN --mount=type=bind,from=build,source=/out/pdf-check,target=/tmp/pdf-check \
    /tmp/pdf-check
EXPOSE 8080
CMD ["/app/api"]
