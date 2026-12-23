# Core's source at the version go.mod pins (the module petalbook.app/core,
# checked against go.sum), as a writable tree in /core: the web app is built
# from it, so the image embeds the web app of exactly the Core its Go code is
# built against. The same as "make core-tree".
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS core
ENV GOWORK=off
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download petalbook.app/core \
    && cp -R "$(go list -m -f '{{.Dir}}' petalbook.app/core)" /core \
    && chmod -R u+w /core \
    && go list -m -f '{{with .Replace}}{{.Version}}{{else}}{{.Version}}{{end}}' petalbook.app/core > /core-version

# The web app (Core's web/), built once on the build machine's own architecture.
FROM --platform=$BUILDPLATFORM node:26-alpine AS web
COPY --from=core /core /core
COPY --from=core /core-version /core-version
WORKDIR /core/web
# PETALBOOK_WEB_BUILD: as "make core-web".
RUN npm ci && PETALBOOK_WEB_BUILD="$(sed -E 's/^.*[0-9]{14}-([0-9a-f]{12})$/\1/' /core-version)" npm run build

# The server with the web app embedded. Cross-compiled instead of emulated:
# the binary is static (no cgo), so the build machine can make any target.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ENV GOWORK=off CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
# Fill the directory internal/webdist embeds, with the stamp naming the Core
# it was built from (see the Makefile's release target).
RUN find internal/webdist/dist -mindepth 1 ! -name placeholder.txt -delete
COPY --from=web /core/web/dist/ internal/webdist/dist/
COPY --from=core /core-version internal/webdist/dist/.core-version
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/petalbook ./cmd/petalbook

# git runs every repository operation and ssh reaches remotes over ssh (the
# server starts them by those names); ca-certificates is for https remotes
# and single sign-on providers.
FROM alpine:3.24
RUN apk add --no-cache git openssh-client ca-certificates \
    && adduser -D -u 10001 petalbook \
    && mkdir /data && chown petalbook:petalbook /data
COPY --from=build /out/petalbook /usr/local/bin/petalbook
USER petalbook
ENV HOME=/home/petalbook
VOLUME /data
EXPOSE 8080
# Accounts mode on every interface. Give --public-url (the address people open)
# and anything else after the image name; that replaces the default command,
# so repeat --data and --listen if you still want them.
ENTRYPOINT ["petalbook"]
CMD ["serve", "--data", "/data", "--listen", ":8080"]
