# syntax=docker/dockerfile:1

# MediaMTX is only used as a build stage to obtain its static binary. The
# resulting image is a single container: ftp2rtsp supervises MediaMTX and
# ffmpeg as child processes.
FROM bluenviron/mediamtx:1.22.1@sha256:6f34ff2cb70de9822abf090b51e9a99cebf90f763b764e2364931df9cc27219a AS mediamtx

FROM golang:1.26-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS build
ARG CI_VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${CI_VERSION}" -o /out/ftp2rtsp ./cmd/ftp2rtsp

FROM alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
RUN apk add --no-cache ffmpeg ca-certificates tzdata \
 && adduser -D -u 10001 ftp2rtsp \
 && mkdir /data && chown ftp2rtsp:ftp2rtsp /data
COPY --from=mediamtx /mediamtx /usr/local/bin/mediamtx
COPY --from=build /out/ftp2rtsp /usr/local/bin/ftp2rtsp
USER ftp2rtsp
ENV DATA_DIR=/data
VOLUME /data
# FTP control, RTSP (TCP), RTP/RTCP (UDP) and the default FTP passive port range
EXPOSE 2121 8554 8000/udp 8001/udp 30000-30009
ENTRYPOINT ["/usr/local/bin/ftp2rtsp"]
