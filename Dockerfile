# syntax=docker/dockerfile:1
#
# The published image: ghcr.io/drycc/signpost. One container supervises
# signpostd and syncd with s6-svscan (the Gitea docker/root pattern).
#
# signpostd and syncd run as different users. The entrypoint moves the bucket
# credentials into a syncd-only environment file and clears them from the
# supervisor environment, so the public redirector process cannot read them.

FROM --platform=$BUILDPLATFORM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
        go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/signpostd ./cmd/signpostd && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
        go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/syncd ./cmd/syncd && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
        go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/signctl ./cmd/signctl

FROM alpine:3 AS runtime
# The server and many users are in mainland China; use the Aliyun Alpine mirror
# instead of the default CDN.
RUN sed -i 's#https://cdn.alpinelinux.org#https://mirrors.aliyun.com/alpine#g' /etc/apk/repositories && \
    apk add --no-cache ca-certificates s6 su-exec && \
    addgroup -S -g 10001 signpost && \
    adduser -S -D -H -u 10001 -G signpost signpost && \
    addgroup -S -g 10002 signpost-sync && \
    adduser -S -D -H -u 10002 -G signpost-sync signpost-sync

COPY --from=build /src/LICENSE /usr/local/share/doc/signpost/LICENSE
COPY --from=build /out/signpostd /usr/local/bin/signpostd
COPY --from=build /out/syncd /usr/local/bin/syncd
COPY --from=build /out/signctl /usr/local/bin/signctl
COPY docker/root/ /
RUN chmod 0755 /usr/bin/entrypoint \
    /etc/s6/.s6-svscan/finish \
    /etc/s6/signpostd/run \
    /etc/s6/syncd/run

EXPOSE 8080
ENTRYPOINT ["/usr/bin/entrypoint"]
