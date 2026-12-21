// unifi-usb presents a USB webcam as an ONVIF camera that UniFi Protect can adopt.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

type Config struct {
	Device   string
	Audio    string
	Width    int
	Height   int
	FPS      int
	Bitrate  int // kbps
	Encoder  string
	Name     string
	HTTPPort int
	RTSPPort int
	IP       net.IP
	Iface    *net.Interface
}

// GOP is the number of frames from one keyframe to the next.
func (c Config) GOP() int { return 2 * c.FPS }

func main() {
	log.SetFlags(log.Ltime)
	var cfg Config
	var size, iface, user, pass string
	var list bool
	flag.StringVar(&cfg.Device, "device", "auto", `video device, "auto" for the first USB camera, or "test" for a generated picture`)
	flag.StringVar(&cfg.Audio, "audio", "auto", `"auto" uses the webcam's own microphone, "off", or an ALSA device such as plughw:1,0`)
	flag.StringVar(&size, "size", "1280x720", "wanted picture size; the closest one the camera offers is used")
	flag.IntVar(&cfg.FPS, "fps", 30, "frames per second")
	flag.IntVar(&cfg.Bitrate, "bitrate", 3000, "video bitrate in kbps")
	flag.StringVar(&cfg.Encoder, "encoder", "libx264", "ffmpeg H.264 encoder")
	flag.StringVar(&cfg.Name, "name", "USB Camera", "camera name shown in Protect")
	flag.StringVar(&iface, "interface", "", "network interface to serve on (default: the one with the default route)")
	flag.IntVar(&cfg.HTTPPort, "http-port", 8080, "ONVIF port")
	flag.IntVar(&cfg.RTSPPort, "rtsp-port", 8554, "RTSP port")
	flag.StringVar(&user, "user", "admin", "user name to enter in Protect")
	flag.StringVar(&pass, "pass", "", "password to enter in Protect (or set UNIFI_USB_PASSWORD)")
	flag.BoolVar(&list, "list", false, "list USB cameras and exit")
	flag.Parse()

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		log.Fatal("ffmpeg is not installed")
	}
	if list {
		listCameras()
		return
	}
	if pass == "" {
		pass = os.Getenv("UNIFI_USB_PASSWORD")
	}
	if pass == "" {
		log.Fatal("set a password with -pass or UNIFI_USB_PASSWORD; you will enter it in Protect")
	}
	if _, err := fmt.Sscanf(size, "%dx%d", &cfg.Width, &cfg.Height); err != nil || cfg.Width < 16 || cfg.Height < 16 {
		log.Fatalf("bad -size %q, want something like 1280x720", size)
	}
	if cfg.FPS < 1 || cfg.Bitrate < 1 {
		log.Fatal("-fps and -bitrate must be positive")
	}
	var err error
	if cfg.Iface, cfg.IP, err = findInterface(iface); err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	auth := NewAuth(user, pass)
	hub := NewHub(cfg.Width, cfg.Height)
	capture, err := NewCapture(cfg, hub)
	if err != nil {
		log.Fatal(err)
	}
	fail := make(chan error, 3)
	go func() { fail <- (&RTSPServer{hub: hub, auth: auth}).Listen(cfg.IP, cfg.RTSPPort) }()
	onvif := NewONVIF(cfg, hub, auth)
	go func() { fail <- onvif.ListenHTTP() }()
	go func() { fail <- onvif.ListenDiscovery() }()
	done := make(chan struct{})
	go func() { capture.Run(ctx); close(done) }()

	log.Printf("serving %q on %s (%s, MAC %s)", cfg.Name, cfg.IP, cfg.Iface.Name, cfg.Iface.HardwareAddr)
	log.Printf("ONVIF: %s", onvif.url(devicePath))
	log.Printf("RTSP:  %s", onvif.streamURL())

	select {
	case <-ctx.Done():
	case err = <-fail:
		stop()
	}
	<-done
	if err != nil {
		log.Fatal(err)
	}
}

// findInterface returns the named interface, or the default-route one, and its IPv4 address.
func findInterface(name string) (*net.Interface, net.IP, error) {
	var want net.IP
	if name == "" {
		// Connecting a UDP socket sends nothing; it only makes the kernel pick a source address.
		c, err := net.Dial("udp4", "192.0.2.1:9")
		if err != nil {
			return nil, nil, errors.New("no default route; choose an interface with -interface")
		}
		want = c.LocalAddr().(*net.UDPAddr).IP
		c.Close()
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, nil, err
	}
	for i := range ifs {
		if name != "" && ifs[i].Name != name {
			continue
		}
		addrs, _ := ifs[i].Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if ok && n.IP.To4() != nil && (want == nil || n.IP.Equal(want)) {
				return &ifs[i], n.IP.To4(), nil
			}
		}
	}
	return nil, nil, fmt.Errorf("no IPv4 address found on interface %q", name)
}
