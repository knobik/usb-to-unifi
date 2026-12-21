# unifi-usb

Makes a USB webcam, and its microphone if it has one, show up in UniFi Protect
as a third-party ONVIF camera. Proof of concept: one camera, Linux only.

ffmpeg captures and encodes. This program does the rest (camera detection,
RTSP, ONVIF) using only the Go standard library.

## Run

Needs ffmpeg with libx264 (`apt install ffmpeg`), and access to the camera and
sound devices (`sudo usermod -aG video,audio $USER`, then log in again).

```sh
CGO_ENABLED=0 go build .
./unifi-usb -list                                    # cameras, microphones, formats
UNIFI_USB_PASSWORD=choose-one ./unifi-usb -device test   # generated picture and tone
UNIFI_USB_PASSWORD=choose-one ./unifi-usb                # first USB camera
```

`./unifi-usb -h` lists all options. The user name is `admin` unless set with `-user`.

## Run with Docker

ffmpeg is included in the image. Linux hosts only: Docker Desktop on Windows and
macOS does not pass USB cameras through.

```sh
echo 'UNIFI_USB_PASSWORD=choose-one' > .env
docker compose run --rm camera -list     # check that the camera is found
docker compose up -d --build
docker compose logs -f
```

Options such as `-size` go in `command:` in `compose.yaml`. For an ARM machine
such as a Raspberry Pi, run the same commands on that machine. Building its image
on a PC with `docker buildx build --platform linux/arm64` needs QEMU emulation.

## Adopt in Protect

1. Protect 5.0 or newer: enable discovery of third-party cameras in Settings > System.
2. The camera should appear under UniFi Devices. Adopt it with the user name and
   password from above.

Give the machine a fixed IP address. After changing `-size` or `-audio`, remove
the camera from Protect and add it again.

If it does not work:

- **Not found:** the machine and the console must be on the same network, because
  discovery uses multicast. Open TCP 8080 and 8554 and UDP 3702 in the firewall.
- **Found but not adopted:** the program logs every ONVIF call. Look for
  `unsupported call` and `wrong login`. Logins also fail if the clocks of the
  two machines are more than 5 minutes apart.
- **Check the stream without Protect:**
  `ffplay rtsp://admin:choose-one@<ip>:8554/stream`

## Limitations

- One camera. Protect tells cameras apart by MAC address, so a second one on the
  same machine needs its own virtual interface (macvlan), `-interface` and `-device`.
- Encoding runs on the CPU. `-encoder` selects another ffmpeg encoder, but ones
  that need extra setup, such as VAAPI, will not work yet.
- No second low-quality stream, motion events, PTZ or two-way audio.
- Video and audio are not encrypted on the network, as is usual for RTSP.

## License

MIT, see `LICENSE`. ffmpeg is a separate program with its own license.
