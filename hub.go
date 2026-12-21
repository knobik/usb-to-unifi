package main

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"
)

// The stream as ffmpeg encodes it (Capture.args), and as the SDP and the
// ONVIF profile describe it.
const (
	trackVideo = 0
	trackAudio = 1

	payloadVideo = 96
	payloadAudio = 97

	audioRate     = 48000
	audioChannels = 1
	audioKbps     = 64
	// AudioSpecificConfig: AAC-LC, frequency index 3 (which is 48 kHz), channels.
	aacConfig = 2<<11 | 3<<7 | audioChannels<<3
)

const clientQueue = 2048 // packets

func trackName(track int) string { return fmt.Sprintf("track%d", track) }

// Hub passes ffmpeg's packets to the connected clients.
type Hub struct {
	mu       sync.Mutex
	width    int
	height   int
	audio    bool
	sps, pps []byte
	ready    chan struct{} // closed once SPS and PPS are known
	clocks   [2]clock
	clients  map[*client]struct{}
	epoch    time.Time // start of the clock used in sender reports
	keyframe [][]byte  // RTP packets of the last complete keyframe
	partial  [][]byte  // of the one being received
}

// clock relates a track's RTP timestamps to wall time, using when packets
// arrive. ffmpeg's own sender reports are no use for this: each track's start
// at the moment its output was opened, so audio and video disagree.
type clock struct {
	ssrc     [4]byte
	first    time.Time // when the first packet arrived; zero before that
	lastTS   uint32
	ext      int64         // timestamp units since the first packet
	offset   time.Duration // wall time since first, minus media time
	window   time.Duration // smallest offset since the last report
	reported time.Time
	packets  uint32
	octets   uint32
}

const reportInterval = 2 * time.Second

func clockRate(track int) int64 {
	if track == trackAudio {
		return audioRate
	}
	return 90000
}

// update takes an RTP packet and says whether a sender report is due.
// Packets can only be late, never early, so the smallest offset is the truest.
func (k *clock) update(now time.Time, rate int64, rtp []byte) bool {
	ts := binary.BigEndian.Uint32(rtp[4:])
	if k.first.IsZero() {
		*k = clock{first: now, lastTS: ts, reported: now}
		copy(k.ssrc[:], rtp[8:12])
	}
	k.ext += int64(int32(ts - k.lastTS))
	k.lastTS = ts
	k.packets++
	k.octets += uint32(len(rtp) - 12)
	// Whole seconds are converted separately, or this overflows after a day.
	media := time.Duration(k.ext/rate)*time.Second + time.Duration(k.ext%rate*int64(time.Second)/rate)
	off := now.Sub(k.first) - media
	k.window = min(k.window, off)
	k.offset = min(k.offset, off)
	if now.Sub(k.reported) < reportInterval {
		return false
	}
	// Follow slow drift between the camera's clock and ours in both directions.
	k.offset, k.window, k.reported = k.window, time.Hour, now
	return true
}

// report builds an RTCP sender report. Its wall time is the epoch plus the
// time passed since, so that a corrected system clock does not make players jump.
func (k *clock) report(epoch, now time.Time, rate int64) []byte {
	media := now.Sub(k.first) - k.offset
	units := int64(media/time.Second)*rate + int64(media%time.Second)*rate/int64(time.Second)
	ts := k.lastTS + uint32(units-k.ext)
	wall := epoch.Add(now.Sub(epoch))
	b := append([]byte{0x80, 200, 0, 6}, k.ssrc[:]...)
	b = binary.BigEndian.AppendUint32(b, uint32(wall.Unix()+2208988800)) // NTP counts from 1900
	b = binary.BigEndian.AppendUint32(b, uint32(int64(wall.Nanosecond())<<32/1e9))
	b = binary.BigEndian.AppendUint32(b, ts)
	b = binary.BigEndian.AppendUint32(b, k.packets)
	return binary.BigEndian.AppendUint32(b, k.octets)
}

type packet struct {
	track int
	rtcp  bool
	data  []byte
}

type client struct {
	tracks  [2]bool
	waiting bool // for a keyframe
	queue   chan packet
	close   func()
}

func NewHub(w, h int) *Hub {
	return &Hub{width: w, height: h, ready: make(chan struct{}), clients: map[*client]struct{}{}, epoch: time.Now()}
}

// Start announces the format of the capture that is about to begin.
func (h *Hub) Start(width, height int, audio bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.width, h.height, h.audio = width, height, audio
}

// Reset disconnects everyone, because the next capture is a new RTP stream.
func (h *Hub) Reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hasParameterSets() {
		h.ready = make(chan struct{})
	}
	h.sps, h.pps, h.keyframe, h.partial = nil, nil, nil, nil
	h.clocks, h.epoch = [2]clock{}, time.Now()
	for c := range h.clients {
		c.close()
	}
}

// hasParameterSets needs h.mu. h.ready is closed exactly while it is true.
func (h *Hub) hasParameterSets() bool { return h.sps != nil && h.pps != nil }

func (h *Hub) Format() (width, height int, audio bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.width, h.height, h.audio
}

// Keyframe returns the last keyframe as an H.264 byte stream, or nil.
func (h *Hub) Keyframe() []byte {
	h.mu.Lock()
	packets := h.keyframe
	h.mu.Unlock()
	return annexB(packets)
}

// Packet takes one RTP packet from ffmpeg.
func (h *Hub) Packet(track int, data []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if h.clocks[track].update(now, clockRate(track), data) {
		sr := h.clocks[track].report(h.epoch, now, clockRate(track))
		for c := range h.clients {
			if c.tracks[track] && !c.waiting {
				c.send(packet{track, true, sr})
			}
		}
	}
	key := false
	if track == trackVideo {
		sps, pps := parameterSets(data)
		key = sps != nil
		had := h.hasParameterSets()
		if sps != nil {
			h.sps = sps
		}
		if pps != nil {
			h.pps = pps
		}
		if !had && h.hasParameterSets() {
			close(h.ready)
		}
		if key {
			h.partial = nil
		}
		if key || h.partial != nil {
			h.partial = append(h.partial, data)
			if data[1]&0x80 != 0 { // marker: last packet of the picture
				h.keyframe, h.partial = h.partial, nil
			}
		}
	}
	for c := range h.clients {
		if c.waiting && key {
			c.waiting = false
			// Clients need these to align audio and video from the start.
			for t := range h.clocks {
				if !h.clocks[t].first.IsZero() && c.tracks[t] {
					c.send(packet{t, true, h.clocks[t].report(h.epoch, now, clockRate(t))})
				}
			}
		}
		if c.tracks[track] && !c.waiting {
			c.send(packet{track, false, data})
		}
	}
}

func (c *client) send(p packet) {
	select {
	case c.queue <- p:
	default:
		if !c.waiting {
			log.Print("rtsp: a client is too slow, skipping to the next keyframe")
		}
		c.waiting = c.tracks[trackVideo] // too slow: resume at the next keyframe
	}
}

// rtpPayload strips the RTP header.
func rtpPayload(rtp []byte) []byte {
	off := 12 + 4*int(rtp[0]&15)
	if rtp[0]&0x10 != 0 && len(rtp) >= off+4 {
		off += 4 + 4*int(binary.BigEndian.Uint16(rtp[off+2:]))
	}
	return rtp[min(off, len(rtp)):]
}

// splitSTAP returns the NAL units in an aggregation packet.
func splitSTAP(p []byte) (nals [][]byte) {
	for p = p[1:]; len(p) > 2; {
		n := int(binary.BigEndian.Uint16(p))
		if n == 0 || len(p) < 2+n {
			break
		}
		nals = append(nals, p[2:2+n])
		p = p[2+n:]
	}
	return
}

const (
	nalSPS   = 7
	nalPPS   = 8
	nalSTAPA = 24 // several NAL units in one packet
	nalFUA   = 28 // one NAL unit over several packets
)

// parameterSets returns the SPS and PPS in an H.264 RTP packet, if any.
// Encoders put them in front of every keyframe.
func parameterSets(rtp []byte) (sps, pps []byte) {
	p := rtpPayload(rtp)
	if len(p) == 0 {
		return nil, nil
	}
	nals := [][]byte{p}
	if p[0]&31 == nalSTAPA {
		nals = splitSTAP(p)
	}
	for _, n := range nals {
		switch {
		case n[0]&31 == nalSPS && len(n) >= 4: // the SDP needs its first bytes
			sps = n
		case n[0]&31 == nalPPS:
			pps = n
		}
	}
	return
}

// annexB turns RTP packets back into an H.264 byte stream.
func annexB(packets [][]byte) []byte {
	var out []byte
	start := []byte{0, 0, 0, 1}
	for _, rtp := range packets {
		p := rtpPayload(rtp)
		if len(p) < 2 {
			continue
		}
		switch p[0] & 31 {
		case nalSTAPA:
			for _, n := range splitSTAP(p) {
				out = append(append(out, start...), n...)
			}
		case nalFUA:
			if p[1]&0x80 != 0 { // first fragment: rebuild the NAL header
				out = append(append(out, start...), p[0]&0xe0|p[1]&31)
			}
			out = append(out, p[2:]...)
		default:
			out = append(append(out, start...), p...)
		}
	}
	return out
}

// add starts sending to a client, beginning at the next keyframe.
func (h *Hub) add(c *client) {
	h.mu.Lock()
	c.waiting = c.tracks[trackVideo]
	h.clients[c] = struct{}{}
	h.mu.Unlock()
}

func (h *Hub) remove(c *client) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

// sdp describes the stream, waiting a little for a capture that is starting.
func (h *Hub) sdp(ip net.IP) (string, error) {
	h.mu.Lock()
	ready := h.ready
	h.mu.Unlock()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.hasParameterSets() {
		return "", errors.New("the camera is not delivering video")
	}
	b64 := base64.StdEncoding.EncodeToString
	s := fmt.Sprintf("v=0\r\no=- 0 0 IN IP4 %s\r\ns=unifi-usb\r\nc=IN IP4 0.0.0.0\r\nt=0 0\r\na=control:*\r\n", ip)
	s += fmt.Sprintf("m=video 0 RTP/AVP %d\r\na=rtpmap:%[1]d H264/90000\r\n"+
		"a=fmtp:%[1]d packetization-mode=1;profile-level-id=%[2]X;sprop-parameter-sets=%[3]s,%[4]s\r\na=control:%[5]s\r\n",
		payloadVideo, h.sps[1:4], b64(h.sps), b64(h.pps), trackName(trackVideo))
	if h.audio {
		s += fmt.Sprintf("m=audio 0 RTP/AVP %d\r\na=rtpmap:%[1]d MPEG4-GENERIC/%[2]d/%[3]d\r\n"+
			"a=fmtp:%[1]d streamtype=5;profile-level-id=1;mode=AAC-hbr;sizelength=13;indexlength=3;indexdeltalength=3;config=%04[4]X\r\na=control:%[5]s\r\n",
			payloadAudio, audioRate, audioChannels, aacConfig, trackName(trackAudio))
	}
	return s, nil
}
