# syntax=docker/dockerfile:1

# MediaMTX is only used as a build stage to obtain its static binary. The
# resulting image is a single container: ftp2rtsp supervises MediaMTX and
# ffmpeg as child processes.
FROM bluenviron/mediamtx:1.22.1 AS mediamtx

FROM golang:1.26-alpine AS build
ARG CI_VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${CI_VERSION}" -o /out/ftp2rtsp ./cmd/ftp2rtsp

FROM alpine:3.23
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
