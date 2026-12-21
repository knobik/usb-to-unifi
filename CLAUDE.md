# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

Presents a USB webcam (and its microphone) as an ONVIF camera that UniFi Protect can adopt. Proof of concept: one camera, Linux only. Go standard library only; `ffmpeg` is the single runtime dependency.

See `HANDOFF.md` for the current state, what is still untested, and the next step.

## Commands

```sh
CGO_ENABLED=0 go build .                  # binary: ./unifi-usb
go vet ./... && go test -race ./...
go test -run TestClock .                  # single test
UNIFI_USB_PASSWORD=x ./unifi-usb -device test             # generated picture and tone, no webcam needed
ffprobe -rtsp_transport tcp rtsp://admin:x@<ip>:8554/stream   # check the stream (also try udp)
docker compose run --rm camera -list      # container; needs UNIFI_USB_PASSWORD in .env
```

Unit tests do not start ffmpeg. Changes to `ffmpeg.go` arguments or to `hub.go` and `rtsp.go` need an end-to-end run with `-device test`, and ideally with Protect itself.

## Architecture

```
webcam + mic -> ffmpeg child -> RTP over 127.0.0.1 UDP -> Capture -> Hub -> RTSP clients (Protect)
                                                                      \-> last keyframe -> ffmpeg -> /snapshot.jpg
```

- `Capture` (`ffmpeg.go`) supervises ffmpeg. It redetects the camera on every start, and restarts with backoff after an exit, an unplug, or 15 s without video. One UDP socket per track lives as long as the process.
- `Hub` (`hub.go`) is the shared state between everything. ffmpeg does the RTP packetizing; Go relays packets unchanged and only inspects them for SPS/PPS (needed for the SDP), keyframes (new and slow clients start at one) and timestamps. `Hub.Reset` disconnects all clients when ffmpeg stops, because the next run is a new RTP stream.
- `ONVIF` (`onvif.go`) answers WS-Discovery and SOAP. Device and media calls share one `switch` in `answer`, whatever the URL. Unsupported calls are logged; when adoption fails, that log shows what Protect asked for.
- The SDP and the ONVIF profile describe what `Capture.args` tells ffmpeg to encode. The shared values are the constants at the top of `hub.go` and `Config.GOP`; `aacConfig` hard-codes the index for 48 kHz.

## Behaviour that is deliberate

These were found by testing against ffmpeg 6.1 and a real Protect console; do not undo them without testing again.

- **One slice per picture** (`sliced-threads=0`): `-tune zerolatency` alone makes one slice per core. Live view in Protect failed with that and worked after this change.
- **RTCP sender reports are generated in Go** (`clock`), from packet arrival times. ffmpeg's own reports put audio and video over a second apart. They use a shared epoch plus monotonic time, because stepping the system clock made players jump.
- **No second, slower ffmpeg output**: a 1 fps snapshot output starved the audio output for up to a second at a time. Snapshots are decoded on request from the last keyframe instead.
- **`-muxdelay 0`** on the audio output; `-max_delay` had no effect.
- **ffmpeg runs from a locked OS thread**, since `Pdeathsig` is tied to the thread that started it.

## Protect specifics

- Protect identifies cameras by MAC address, so each camera needs its own network interface (e.g. macvlan). The ONVIF UUID and serial number are derived from the interface's MAC.
- Discovery is multicast, so containers need `network_mode: host` or macvlan.
- After changing the picture size or audio, remove the camera from Protect and adopt it again.
- Confirmed with Protect so far: discovery, adoption, and live video of the test source. Not yet confirmed: a real webcam, audio playback, and playing back recordings.
