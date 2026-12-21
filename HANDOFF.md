# Handoff

State as of 2026-12-21, commit `294f7d4`. `README.md` covers usage; `CLAUDE.md`
covers architecture and the decisions not to undo. Update or delete this file as
things below get settled.

## Idea

Plug any USB webcam into a small Linux machine, run one program or container, and
adopt it in UniFi Protect like a normal camera, with sound if it has a microphone.
It should not matter which webcam it is. Protect takes third-party cameras over
ONVIF, so the program pretends to be one.

ffmpeg was chosen over a Go encoder: better picture, less CPU, far less code. The
Go side stays free of third-party modules.

## Where it stands

Confirmed with a real Protect console (UCG Fiber), using `-device test`:
discovery, login, adoption, and moving live video. Protect connects over TCP and
requests both the video and the audio track. The longest session was about a
minute; it ended because the camera was removed from Protect, not because of a fault.

The later cleanup (`hub.go`, shared constants) and the Docker image were checked
with ffmpeg and scripts, not with Protect.

**Never tried:**

- A real webcam: detection, format choice, microphone, unplugging and replugging.
  `camera.go` has only run against made-up data in unit tests.
- Hearing audio in Protect, and playing back a recording.
- Hours of continuous running.
- Building the image on ARM. The Go code does compile for arm64 and arm.

## Next step

The user is connecting a webcam to a Linux machine on the same network as Protect.

1. `./unifi-usb -list`, or `docker compose run --rm --build camera -list`.
2. Start it, adopt it, and go through the "never tried" list.
3. If something fails, start from the `-list` output and the program's log. It
   records every ONVIF call, each stream's setup, and why a stream ended.

If the picture works but there is no sound, Protect may not accept AAC from
third-party cameras; try G.711. That touches `Capture.args`, the constants and SDP
in `hub.go`, and the audio encoder in `onvif.go`.

## Ideas for later, none agreed

- Several cameras: one container each on a Docker `macvlan` network, which gives
  every camera the separate MAC address Protect needs. Wired networks only.
- A `-preset` option for x264, if a Raspberry Pi cannot keep up. In one test
  `superfast` used about 25% less CPU than `veryfast`, `ultrafast` about 55% less.
- Hardware encoding, or passing H.264 through from webcams that produce it.
- A Windows build. On hold at the user's request; they also do not want to use
  `usbipd` to pass a webcam into WSL. It would need DirectShow detection, a
  replacement for `Pdeathsig`, and a discovery check.

## Working with the user

They like to explore options and agree on a plan before code is written, and they
decide when to commit and push.
