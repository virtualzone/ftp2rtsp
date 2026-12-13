# ftp2rtsp

Bridges cameras that can only **upload motion clips via FTP** (for example the
Reolink Solar Floodlight Cam) to **RTSP**, so that tools like
[Frigate](https://frigate.video) can consume them.

```
camera ──FTP──▶ ftp2rtsp ──RTSP──▶ Frigate
         (one account per camera)   rtsp://host:8554/<camera>
```

* One built-in FTP server, one account per camera (each confined to its own directory).
* A watcher notices completed uploads (waits for the file to settle and validates it with `ffprobe`).
* One RTSP stream per camera. The newest clip is played in real time; a clip that arrives while another one is playing replaces it. When nothing is playing, the **last frame is served as a still image**. The last frame survives restarts.
* Everything runs in **one container** (Go binary + ffmpeg + MediaMTX). No frontend, configuration by environment variables only, structured logs on stderr.

The stream always has the same codec, resolution and frame rate (H.264, 2560x1440 at 15 fps by default, no audio). It never restarts between clips, which is what Frigate needs. HEVC clips from the camera are decoded and re-encoded.

> **Note:** the stream is a replay of uploaded clips. It lags the real event by upload time plus clip length and is a still image in between. Use it for detection and notifications; Frigate's recordings of it are not a recording of the camera.

## Quick start

```yaml
# docker-compose.yml (a single service)
services:
  ftp2rtsp:
    image: ghcr.io/virtualzone/ftp2rtsp:latest
    restart: unless-stopped
    ports:
      - "2121:2121"          # FTP control
      - "30000-30009:30000-30009"  # FTP passive data ports
      - "8554:8554"          # RTSP
    environment:
      FTP_PUBLIC_IP: 192.168.1.10      # IP of the docker host, as seen by the camera
      CAMERA_1_NAME: vorgarten
      CAMERA_1_FTP_USER: vorgarten
      CAMERA_1_FTP_PASSWORD: change-me
    volumes:
      - ftp2rtsp-data:/data
volumes:
  ftp2rtsp-data:
```

### Camera (Reolink)

In the camera's FTP settings use: server = docker host, port `2121`, the user/password from
`CAMERA_n_FTP_USER` / `CAMERA_n_FTP_PASSWORD`, remote directory = `/` (any sub-directory
structure the camera creates, e.g. `2026/12/12/`, is fine). Upload videos (MP4); other file types are ignored.
Passive mode (the default of most cameras) needs `FTP_PUBLIC_IP` and the passive port range to be reachable.

### Frigate

```yaml
cameras:
  vorgarten:
    ffmpeg:
      inputs:
        - path: rtsp://ftp2rtsp-host:8554/vorgarten   # add user:password@ if RTSP_READ_USER is set
          roles:
            - detect
    detect:
      width: 2560
      height: 1440
      fps: 5
```

## Configuration

All configuration is done with environment variables. Invalid configuration is reported at startup (exit code 2).

### Cameras (`n` = 1, 2, 3, …)

| Variable | Default | Description |
|---|---|---|
| `CAMERA_n_NAME` | – (required) | RTSP path and name of the upload directory (`a-z0-9_-`, 1–64 chars) |
| `CAMERA_n_FTP_USER` | – (required) | FTP user name (unique per camera) |
| `CAMERA_n_FTP_PASSWORD` | – (required) | FTP password |
| `CAMERA_n_WIDTH`, `CAMERA_n_HEIGHT` | `STREAM_WIDTH` / `STREAM_HEIGHT` | Output size of this camera (even numbers). Clips of another size are scaled and letterboxed |

### Global

| Variable | Default | Description |
|---|---|---|
| `DATA_DIR` | `/data` | Camera uploads go to `DATA_DIR/<camera>/…`; state (last frame) in `DATA_DIR/.state/` |
| `FTP_LISTEN` | `:2121` | FTP listen address |
| `FTP_PASSIVE_PORTS` | `30000-30009` | Passive data port range (publish these ports) |
| `FTP_PUBLIC_IP` | – | IP address announced to clients for passive mode (required behind NAT/Docker) |
| `FTP_TLS_CERT`, `FTP_TLS_KEY` | – | Enable explicit FTPS (AUTH TLS) next to plain FTP |
| `FTP_IDLE_TIMEOUT` | `5m` | Disconnect idle FTP clients |
| `RTSP_LISTEN` | `:8554` | RTSP listen address |
| `RTSP_READ_USER`, `RTSP_READ_PASSWORD` | – | Require credentials for reading streams |
| `STREAM_WIDTH`, `STREAM_HEIGHT` | `2560`, `1440` | Default output size |
| `STREAM_FPS` | `15` | Frame rate while a clip plays |
| `IDLE_FPS` | `5` | Frame rate of the still image while idle (lower = less CPU) |
| `CONSTANT_FPS` | `false` | `true` forces a constant `STREAM_FPS` stream (the still image is duplicated while idle, which costs about as much CPU as playing a clip). Only needed if a client cannot cope with the variable frame rate |
| `ENCODER` | `libx264` | `libx264` (software) or `vaapi` (Intel QuickSync hardware encoding and decoding, see below) |
| `VAAPI_DEVICE` | `/dev/dri/renderD128` | Render node used with `ENCODER=vaapi` |
| `VIDEO_BITRATE` | `4M` | H.264 bitrate |
| `X264_PRESET` | `veryfast` | x264 preset. `ultrafast` uses noticeably less CPU |
| `SETTLE_TIME` | `2s` | An uploaded file must be unchanged for this long before it is processed |
| `RETENTION` | `24h` | Files that are never played (snapshots, rejected clips, leftovers) and empty directories are deleted after this time (minimum `1h`) |
| `RESCAN_INTERVAL` | `1m` | Safety-net scan for clips whose file system events were missed |
| `FRAME_TIMEOUT` | `10s` | A clip is aborted and discarded if the decoder produces no frame for this long |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `LOG_FORMAT` | `text` | `text` or `json` |
| `FFMPEG_PATH`, `FFPROBE_PATH`, `MEDIAMTX_PATH` | `ffmpeg`, `ffprobe`, `mediamtx` | Binary locations (the image has them on `PATH`) |

## Behaviour

* **Newest wins:** if a clip arrives while another one plays, playback switches to the new clip immediately.
* **Clips are deleted** after playback (or when skipped / unreadable). Only the last frame (`.state/<camera>/last.jpg`) is kept. Other uploaded files (e.g. JPEG snapshots) and clips that fail validation are removed after `RETENTION`.
* **Untrusted input:** clips are only decoded as MP4/MOV and ffmpeg is not allowed to follow references to other files or URLs, so a disguised playlist or script is rejected.
* **After a restart** the last frame is restored from disk. Clips found on disk at startup are not played; the newest is used to recover the last frame if none is stored, then all are deleted. Without any frame a black picture is served.
* **Cameras can only upload:** they can create directories, upload, rename and delete inside their directory; downloads are denied.
* **Variable frame rate:** while idle the still image is encoded at `IDLE_FPS`, while a clip plays at `STREAM_FPS`. A keyframe is sent at least every 2 seconds in both cases. Players that guess the frame rate from the stream may report a different value than either.
* **CPU:** the stream is encoded continuously. To reduce the load, lower `STREAM_WIDTH/HEIGHT`, `STREAM_FPS` and `IDLE_FPS`, use `X264_PRESET=ultrafast`, or use hardware encoding.

## Hardware encoding (Intel QuickSync)

On Intel CPUs with an integrated GPU (for example the N100) `ENCODER=vaapi` moves the H.264 encoding and the HEVC decoding of the clips to the GPU. The amd64 image contains the Intel media driver. Pass the render node into the container and give the container user access to it:

```yaml
services:
  ftp2rtsp:
    image: ghcr.io/virtualzone/ftp2rtsp:latest
    devices:
      - /dev/dri:/dev/dri
    group_add:
      - "105"   # numeric group id of the "render" group on the host: getent group render
    environment:
      ENCODER: vaapi
      # VAAPI_DEVICE: /dev/dri/renderD128
```

The container refuses to start with a clear message if the device cannot be opened. `X264_PRESET` has no effect with `vaapi`. Clips that the GPU cannot decode are decoded in software. Check `vainfo` on the host if the encoder keeps restarting: the log then shows ffmpeg's error.

## Logging

Structured logs (`log/slog`) go to stderr. Every line carries a `component` (`ftp`, `watcher`, `streamer`, `mediamtx`, `ffmpeg`) and, where relevant, `camera` and `file`. Logged events include FTP logins (failed and successful), upload start/end with size and duration, clip detection and validation, playback start/end/pre-emption, and start/exit/restart of MediaMTX and ffmpeg processes (with the last output lines on failure). Use `LOG_LEVEL=debug` for ffmpeg/MediaMTX output.

## Development

```bash
go vet ./... && go test -race -cover ./...
```

Tests that need `ffmpeg`/`ffprobe` are skipped when they are not installed. The full end-to-end test additionally needs a MediaMTX binary:

```bash
FTP2RTSP_E2E_MEDIAMTX=/path/to/mediamtx go test -race ./internal/app -run EndToEnd -v
```

Pull request titles must follow [Conventional Commits](https://www.conventionalcommits.org) (e.g. `fix(ftp): …`). [release-please](https://github.com/googleapis/release-please) opens a release PR on `main`; merging it tags the release and publishes `ghcr.io/virtualzone/ftp2rtsp:<version>` and `:latest`.
