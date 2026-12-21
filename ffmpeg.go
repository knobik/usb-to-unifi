package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os/exec"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	trackVideo = 0
	trackAudio = 1

	payloadVideo = 96
	payloadAudio = 97

	stallTimeout = 15 * time.Second
)

// Capture keeps ffmpeg running and feeds its output to the hub.
type Capture struct {
	cfg       Config
	hub       *Hub
	conns     [2]*net.UDPConn // RTP from ffmpeg, one socket per track
	lastVideo atomic.Int64
}

func NewCapture(cfg Config, hub *Hub) (*Capture, error) {
	c := &Capture{cfg: cfg, hub: hub}
	for i := range c.conns {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		conn.SetReadBuffer(4 << 20) // keyframes arrive as bursts
		c.conns[i] = conn
		go c.receive(i, conn)
	}
	return c, nil
}

func (c *Capture) receive(track int, conn *net.UDPConn) {
	buf := make([]byte, 65536)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return
		}
		if n < 12 {
			continue
		}
		if track == trackVideo {
			c.lastVideo.Store(time.Now().UnixNano())
		}
		c.hub.Packet(track, bytes.Clone(buf[:n]))
	}
}

// Run captures until ctx ends, starting again after errors and unplugging.
func (c *Capture) Run(ctx context.Context) {
	// Pdeathsig follows the thread that started ffmpeg, so stay on one thread.
	runtime.LockOSThread()
	const minWait, maxWait = time.Second, 30 * time.Second
	wait := minWait
	for {
		start := time.Now()
		err := c.runOnce(ctx)
		c.hub.Reset()
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			wait = minWait
		}
		log.Printf("capture stopped: %v; retrying in %s", err, wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, maxWait)
	}
}

func (c *Capture) runOnce(ctx context.Context) error {
	var video, audio []string
	w, h := c.cfg.Width, c.cfg.Height
	if c.cfg.Device == "test" {
		video = []string{"-re", "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=s=%dx%d:r=%d", w, h, c.cfg.FPS)}
		if c.cfg.Audio != "off" {
			audio = []string{"-re", "-f", "lavfi", "-i", "sine=440:r=48000"}
		}
	} else {
		cam, err := findCamera(c.cfg.Device)
		if err != nil {
			return err
		}
		fs, err := probeFormats(ctx, cam.Device, w, h)
		if err != nil {
			return err
		}
		f, _ := chooseFormat(fs, w, h)
		w, h = f.Width, f.Height
		log.Printf("using %s (%s), %s %dx%d", cam.Name, cam.Device, f.Name, w, h)
		video = []string{"-thread_queue_size", "512", "-f", "v4l2", "-input_format", f.Name,
			"-video_size", fmt.Sprintf("%dx%d", w, h), "-framerate", fmt.Sprint(c.cfg.FPS), "-i", cam.Device}
		mic := cam.Mic
		if c.cfg.Audio != "auto" {
			mic = c.cfg.Audio
		}
		if mic != "" && mic != "off" {
			if err := probeMic(ctx, mic); err != nil {
				log.Printf("microphone %s does not work, continuing without audio: %v", mic, err)
			} else {
				log.Printf("using microphone %s", mic)
				audio = []string{"-thread_queue_size", "512", "-f", "alsa", "-i", mic}
			}
		}
	}
	// H.264 4:2:0 needs even dimensions.
	w, h = w&^1, h&^1
	c.hub.Start(w, h, audio != nil)
	return c.ffmpeg(ctx, c.args(video, audio, w, h))
}

func (c *Capture) args(video, audio []string, w, h int) []string {
	rtp := func(track int) string {
		return fmt.Sprintf("rtp://%s?pkt_size=1400", c.conns[track].LocalAddr())
	}
	kbps := fmt.Sprintf("%dk", c.cfg.Bitrate)
	a := []string{"-hide_banner", "-nostdin", "-nostats", "-v", "error"}
	a = append(a, video...)
	a = append(a, audio...)
	a = append(a, "-map", "0:v",
		"-vf", fmt.Sprintf("fps=%d,crop=%d:%d:0:0,scale=out_range=tv:out_color_matrix=bt709,format=yuv420p", c.cfg.FPS, w, h),
		"-color_range", "tv", "-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709", "-c:v", c.cfg.Encoder)
	if c.cfg.Encoder == "libx264" {
		// zerolatency alone cuts pictures into one slice per CPU core, which some
		// players mistake for separate pictures. Two frame threads cost one frame of delay.
		a = append(a, "-threads", "2", "-x264-params", "sliced-threads=0", "-preset", "veryfast", "-tune", "zerolatency", "-profile:v", "main", "-sc_threshold", "0")
	}
	a = append(a, "-b:v", kbps, "-maxrate", kbps, "-bufsize", kbps, "-g", fmt.Sprint(2*c.cfg.FPS), "-bf", "0",
		"-payload_type", fmt.Sprint(payloadVideo), "-rtpflags", "skip_rtcp", "-f", "rtp", rtp(trackVideo))
	if audio != nil {
		a = append(a, "-map", "1:a", "-c:a", "aac", "-ac", "1", "-ar", "48000", "-b:a", "64k",
			"-muxdelay", "0", // send each audio frame at once instead of collecting them
			"-payload_type", fmt.Sprint(payloadAudio), "-rtpflags", "skip_rtcp", "-f", "rtp", rtp(trackAudio))
	}
	return a
}

func (c *Capture) ffmpeg(ctx context.Context, args []string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = 2 * time.Second
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	c.lastVideo.Store(time.Now().UnixNano())
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if time.Since(time.Unix(0, c.lastVideo.Load())) > stallTimeout {
					cancel(fmt.Errorf("no video for %s", stallTimeout))
				}
			}
		}
	}()
	logged := make(chan struct{})
	go func() {
		defer close(logged)
		for s := bufio.NewScanner(stderr); s.Scan(); {
			log.Printf("ffmpeg: %s", s.Text())
		}
		io.Copy(io.Discard, stderr)
	}()
	<-logged // Wait closes the pipe, so it must be drained first.
	err = cmd.Wait()
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err == nil {
		err = errors.New("ffmpeg ended")
	}
	return err
}

// decodeJPEG makes a JPEG from an H.264 keyframe.
func decodeJPEG(ctx context.Context, keyframe []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "h264", "-i", "pipe:0", "-frames:v", "1",
		"-vf", "scale=out_range=pc,format=yuvj420p", "-c:v", "mjpeg", "-q:v", "4", "-f", "image2pipe", "pipe:1")
	cmd.Stdin = bytes.NewReader(keyframe)
	img, err := cmd.Output()
	if err == nil && len(img) == 0 {
		err = errors.New("ffmpeg made no picture")
	}
	return img, err
}
