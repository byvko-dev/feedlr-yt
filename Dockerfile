FROM node:26.12.1-bookworm AS frontend-builder

WORKDIR /workspace

# cache frontend deps
COPY package.json package-lock.json ./
RUN npm ci
COPY web/package.json web/package-lock.json ./web/
RUN npm --prefix web ci

COPY . ./
RUN npm run build

FROM rust:1.91.1-bookworm AS core-builder

WORKDIR /workspace
COPY scripts/build-youtube-tv-core.sh scripts/
RUN scripts/build-youtube-tv-core.sh

FROM golang:1.27.3-bookworm AS builder

WORKDIR /workspace

# cache deps
COPY go.mod go.sum ./
RUN --mount=type=cache,target=$GOPATH/pkg/mod go mod download

COPY . ./
COPY --from=frontend-builder /workspace/assets /workspace/assets
COPY --from=core-builder /workspace/third_party/youtube-tv-core/core/include third_party/youtube-tv-core/core/include
COPY --from=core-builder /workspace/third_party/youtube-tv-core/core/target/release/libyoutube_tv_core.a third_party/youtube-tv-core/core/target/release/

# build the final binary
RUN --mount=type=cache,target=$GOPATH/pkg/mod CGO_ENABLED=1 GOOS=linux go build -ldflags='-s -w' -trimpath -o app .

FROM debian:stable-slim

RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg && rm -rf /var/lib/apt/lists/*

ENV TZ=Etc/UTC
ENV ZONEINFO=/zoneinfo.zip
COPY --from=builder /usr/local/go/lib/time/zoneinfo.zip /
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

COPY --from=builder /workspace/app /usr/bin/app

ENTRYPOINT [ "app" ]
