# The web app (Core's, in core/web), built once on the build machine's own architecture.
FROM --platform=$BUILDPLATFORM node:26-alpine AS web
WORKDIR /src/core/web
COPY core/web/package.json core/web/package-lock.json ./
RUN npm ci
COPY core/web/ ./
# The web tests share the excerpt cases with the Go tests (core/engine/page/testdata),
# and the build type-checks them, so that one file comes along.
COPY core/engine/page/testdata/excerpts.json /src/core/engine/page/testdata/excerpts.json
RUN npm run build

# The server with the web app embedded. Cross-compiled instead of emulated:
# the binary is static (no cgo), so the build machine can make any target.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ENV GOWORK=off CGO_ENABLED=0
WORKDIR /src
# The server requires Core, which go.mod replaces with the nested module core/.
COPY go.mod go.sum ./
COPY core/go.mod core/go.sum core/
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY core/cmd/ core/cmd/
COPY core/engine/ core/engine/
COPY core/client/ core/client/
COPY core/internal/ core/internal/
COPY core/testguard/ core/testguard/
# Fill the directory internal/webdist embeds (see the Makefile's release target).
RUN find internal/webdist/dist -mindepth 1 ! -name placeholder.txt -delete
COPY --from=web /src/core/web/dist/ internal/webdist/dist/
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
