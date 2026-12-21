package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Camera struct {
	Device string // /dev/videoN
	Name   string
	Mic    string // ALSA device, empty if the camera has no microphone
}

type Format struct {
	Name          string // ffmpeg input_format
	Compressed    bool
	Width, Height int
}

func readTrim(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

// usbParent walks up from a sysfs device to the USB device that owns it.
func usbParent(path string) string {
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	for ; len(p) > 1; p = filepath.Dir(p) {
		if _, err := os.Stat(filepath.Join(p, "idVendor")); err == nil {
			return p
		}
	}
	return ""
}

// findCameras lists USB capture devices. sys is /sys except in tests.
func findCameras(sys string) []Camera {
	nodes, _ := filepath.Glob(filepath.Join(sys, "class/video4linux/video*"))
	num := func(p string) int {
		n, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(p), "video"))
		return n
	}
	sort.Slice(nodes, func(i, j int) bool { return num(nodes[i]) < num(nodes[j]) })
	var cams []Camera
	for _, n := range nodes {
		// Index 0 is the picture; UVC cameras add further nodes for metadata.
		if readTrim(filepath.Join(n, "index")) != "0" {
			continue
		}
		usb := usbParent(filepath.Join(n, "device"))
		if usb == "" {
			continue
		}
		c := Camera{Device: "/dev/" + filepath.Base(n), Name: readTrim(filepath.Join(n, "name"))}
		if cards, _ := filepath.Glob(filepath.Join(usb, "*/sound/card*")); len(cards) > 0 {
			c.Mic = "plughw:" + strings.TrimPrefix(filepath.Base(cards[0]), "card") + ",0"
		}
		cams = append(cams, c)
	}
	return cams
}

// findCamera resolves the -device flag.
func findCamera(device string) (Camera, error) {
	cams := findCameras("/sys")
	if device == "auto" {
		if len(cams) == 0 {
			return Camera{}, errors.New("no USB camera found")
		}
		return cams[0], nil
	}
	real, err := filepath.EvalSymlinks(device) // allows /dev/v4l/by-id/...
	if err != nil {
		return Camera{}, err
	}
	for _, c := range cams {
		if c.Device == real {
			return c, nil
		}
	}
	return Camera{Device: real, Name: real}, nil
}

var (
	formatLine = regexp.MustCompile(`\] (Raw|Compressed)\s*:\s*(\S+)\s*:.*?:([^:]*)$`)
	sizeItem   = regexp.MustCompile(`(\d+)x(\d+)`)
	sizeRange  = regexp.MustCompile(`\{(\d+)-(\d+), *\d+\}x\{(\d+)-(\d+), *\d+\}`)
)

// parseFormats reads ffmpeg's "-list_formats all" output. Cameras that accept
// a range of sizes get one entry, the wanted size limited to that range.
func parseFormats(out string, w, h int) []Format {
	var fs []Format
	for _, line := range strings.Split(out, "\n") {
		m := formatLine.FindStringSubmatch(strings.TrimRight(line, " \r"))
		if m == nil || m[2] == "Unsupported" {
			continue
		}
		f := Format{Name: m[2], Compressed: m[1] == "Compressed"}
		if r := sizeRange.FindStringSubmatch(m[3]); r != nil {
			f.Width = min(max(w, atoi(r[1])), atoi(r[2]))
			f.Height = min(max(h, atoi(r[3])), atoi(r[4]))
			fs = append(fs, f)
			continue
		}
		for _, s := range sizeItem.FindAllStringSubmatch(m[3], -1) {
			f.Width, f.Height = atoi(s[1]), atoi(s[2])
			fs = append(fs, f)
		}
	}
	return fs
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// chooseFormat prefers MJPEG, because raw video at HD sizes rarely fits
// through USB 2 at full speed, then raw, then other compressed formats.
// Within a kind it takes the size closest to the wanted one.
func chooseFormat(fs []Format, w, h int) (Format, bool) {
	rank := func(f Format) int {
		switch {
		case f.Name == "mjpeg":
			return 0
		case !f.Compressed:
			return 1
		}
		return 2
	}
	diff := func(f Format) int { return max(f.Width-w, w-f.Width) + max(f.Height-h, h-f.Height) }
	var best Format
	for i, f := range fs {
		if i == 0 || rank(f) < rank(best) || rank(f) == rank(best) && diff(f) < diff(best) {
			best = f
		}
	}
	return best, len(fs) > 0
}

func probeFormats(ctx context.Context, device string, w, h int) ([]Format, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// ffmpeg always exits with an error after listing formats, so judge by the output.
	out, _ := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-nostdin", "-f", "v4l2", "-list_formats", "all", "-i", device).CombinedOutput()
	fs := parseFormats(string(out), w, h)
	if len(fs) == 0 {
		return nil, fmt.Errorf("no usable formats on %s: %s", device, strings.TrimSpace(string(out)))
	}
	return fs, nil
}

func probeMic(ctx context.Context, device string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-f", "alsa", "-i", device, "-t", "0.3", "-f", "null", "-").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func listCameras() {
	cams := findCameras("/sys")
	if len(cams) == 0 {
		fmt.Println("no USB cameras found")
	}
	for _, c := range cams {
		mic := c.Mic
		if mic == "" {
			mic = "none"
		}
		fmt.Printf("%s  %s  (microphone: %s)\n", c.Device, c.Name, mic)
		fs, err := probeFormats(context.Background(), c.Device, 1280, 720)
		if err != nil {
			fmt.Println("  ", err)
		}
		for _, f := range fs {
			fmt.Printf("   %-10s %dx%d\n", f.Name, f.Width, f.Height)
		}
	}
}
