FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod *.go ./
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /unifi-usb .

FROM alpine:3.22
RUN apk add --no-cache ffmpeg alsa-lib
COPY --from=build /unifi-usb /usr/local/bin/unifi-usb
ENTRYPOINT ["unifi-usb"]
