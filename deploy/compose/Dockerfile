# syntax=docker/dockerfile:1

# Images for the local full stack in deploy/docker-compose.yaml.
#
# One target per binary on purpose: the redirector image must not carry the
# bucket write path that syncd needs. Build a single target with
#
#   docker build -f deploy/compose/Dockerfile --target signpostd -t signpostd .
#
# The compose file passes the target name itself.

FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/signpostd ./cmd/signpostd && \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/syncd ./cmd/syncd && \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/signctl ./cmd/signctl && \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/geoipupdate ./cmd/geoipupdate

# The runtime keeps a shell and wget so compose healthchecks and signctl one-off
# runs work without a second image. The CA bundle comes from the build stage so
# the runtime stage needs no package download.
FROM alpine:3 AS runtime
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65532:65532

FROM runtime AS signpostd
COPY --from=build /out/signpostd /usr/local/bin/signpostd
ENTRYPOINT ["/usr/local/bin/signpostd"]

FROM runtime AS syncd
COPY --from=build /out/syncd /usr/local/bin/syncd
ENTRYPOINT ["/usr/local/bin/syncd"]

FROM runtime AS signctl
COPY --from=build /out/signctl /usr/local/bin/signctl
ENTRYPOINT ["/usr/local/bin/signctl"]
FROM runtime AS geoipupdate
COPY --from=build /out/geoipupdate /usr/local/bin/geoipupdate
ENTRYPOINT ["/usr/local/bin/geoipupdate"]
