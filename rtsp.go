package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	streamPath     = "/stream"
	writeTimeout   = 10 * time.Second
	sessionTimeout = 60 // seconds, announced to clients
	clientQueue    = 2048
)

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
	started  bool
	ssrc     [4]byte
	first    time.Time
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
		return 48000
	}
	return 90000
}

// update takes an RTP packet and says whether a sender report is due.
// Packets can only be late, never early, so the smallest offset is the truest.
func (k *clock) update(now time.Time, rate int64, rtp []byte) bool {
	ts := binary.BigEndian.Uint32(rtp[4:])
	if !k.started {
		*k = clock{started: true, first: now, lastTS: ts, reported: now}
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
	wall := time.Unix(0, epoch.UnixNano()).Add(now.Sub(epoch))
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
	if h.sps != nil && h.pps != nil {
		h.ready = make(chan struct{})
	}
	h.sps, h.pps, h.keyframe, h.partial = nil, nil, nil, nil
	h.clocks, h.epoch = [2]clock{}, time.Now()
	for c := range h.clients {
		c.close()
	}
}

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
		had := h.sps != nil && h.pps != nil
		if sps != nil {
			h.sps = sps
		}
		if pps != nil {
			h.pps = pps
		}
		if !had && h.sps != nil && h.pps != nil {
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
				if h.clocks[t].started && c.tracks[t] {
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

func (h *Hub) add(c *client) {
	h.mu.Lock()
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
	if h.sps == nil || h.pps == nil {
		return "", errors.New("the camera is not delivering video")
	}
	b64 := base64.StdEncoding.EncodeToString
	s := fmt.Sprintf("v=0\r\no=- 0 0 IN IP4 %s\r\ns=unifi-usb\r\nc=IN IP4 0.0.0.0\r\nt=0 0\r\na=control:*\r\n", ip)
	s += fmt.Sprintf("m=video 0 RTP/AVP %d\r\na=rtpmap:%[1]d H264/90000\r\n"+
		"a=fmtp:%[1]d packetization-mode=1;profile-level-id=%[2]X;sprop-parameter-sets=%[3]s,%[4]s\r\na=control:track0\r\n",
		payloadVideo, h.sps[1:4], b64(h.sps), b64(h.pps))
	if h.audio {
		// config 1188 is AAC-LC, 48 kHz, mono, as set up in Capture.args.
		s += fmt.Sprintf("m=audio 0 RTP/AVP %d\r\na=rtpmap:%[1]d MPEG4-GENERIC/48000/1\r\n"+
			"a=fmtp:%[1]d streamtype=5;profile-level-id=1;mode=AAC-hbr;sizelength=13;indexlength=3;indexdeltalength=3;config=1188\r\na=control:track1\r\n",
			payloadAudio)
	}
	return s, nil
}

type RTSPServer struct {
	hub  *Hub
	auth *Auth
}

func (s *RTSPServer) Listen(ip net.IP, port int) error {
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip, Port: port})
	if err != nil {
		return err
	}
	return s.serve(l)
}

func (s *RTSPServer) serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go s.handle(c)
	}
}

type rtspConn struct {
	net.Conn
	srv      *RTSPServer
	br       *bufio.Reader
	wmu      sync.Mutex
	authed   bool
	session  string
	client   *client
	playing  bool
	done     chan struct{}
	channels [2]byte     // interleaved channel of each track's RTP
	udp      [2]*udpPair // set for tracks sent over UDP
	peers    [2][2]*net.UDPAddr
}

// udpPair is the server's RTP and RTCP socket for one track.
type udpPair [2]*net.UDPConn

func (s *RTSPServer) handle(nc net.Conn) {
	c := &rtspConn{Conn: nc, srv: s, br: bufio.NewReader(nc), done: make(chan struct{})}
	c.client = &client{queue: make(chan packet, clientQueue), close: func() { nc.Close() }}
	start, reason := time.Now(), error(nil)
	defer func() {
		nc.Close()
		s.hub.remove(c.client)
		close(c.done)
		for _, p := range c.udp {
			if p != nil {
				p[0].Close()
				p[1].Close()
			}
		}
		if c.playing {
			log.Printf("rtsp: %s disconnected after %s: %v", nc.RemoteAddr(), time.Since(start).Round(time.Second), reason)
		}
	}()
	for {
		if c.playing && !c.anyUDP() {
			nc.SetReadDeadline(time.Time{}) // failing writes reveal a dead TCP client
		} else {
			nc.SetReadDeadline(time.Now().Add(2 * sessionTimeout * time.Second))
		}
		if reason = c.next(); reason != nil {
			return
		}
	}
}

func (c *rtspConn) anyUDP() bool { return c.udp[0] != nil || c.udp[1] != nil }

// next handles one request or skips one interleaved packet.
func (c *rtspConn) next() error {
	b, err := c.br.Peek(1)
	if err != nil {
		return err
	}
	if b[0] == '$' {
		h := make([]byte, 4)
		if _, err := io.ReadFull(c.br, h); err != nil {
			return err
		}
		_, err := c.br.Discard(int(binary.BigEndian.Uint16(h[2:])))
		return err
	}
	line, hdr, err := readHead(c.br)
	if err != nil {
		return err
	}
	if n, _ := strconv.Atoi(hdr.Get("Content-Length")); n > 0 {
		if n > 1<<16 {
			return errors.New("request body too large")
		}
		if _, err := c.br.Discard(n); err != nil {
			return err
		}
	}
	f := strings.Fields(line)
	if len(f) != 3 || !strings.HasPrefix(f[2], "RTSP/1.") {
		return errors.New("bad request line")
	}
	return c.request(f[0], f[1], hdr)
}

// readHead reads the request line and headers, up to 16 KiB.
func readHead(br *bufio.Reader) (string, textproto.MIMEHeader, error) {
	line, size := "", 0
	hdr := textproto.MIMEHeader{}
	for {
		b, err := br.ReadSlice('\n')
		if err != nil {
			return "", nil, err
		}
		if size += len(b); size > 16<<10 {
			return "", nil, errors.New("request too large")
		}
		s := strings.TrimSpace(string(b))
		switch {
		case line == "" && s == "": // stray blank line between requests
		case line == "":
			line = s
		case s == "":
			return line, hdr, nil
		default:
			k, v, _ := strings.Cut(s, ":")
			hdr.Add(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}
}

func (c *rtspConn) reply(hdr textproto.MIMEHeader, status, body string, extra ...string) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, "RTSP/1.0 %s\r\nCSeq: %s\r\nServer: unifi-usb\r\n", status, hdr.Get("Cseq"))
	if c.session != "" {
		fmt.Fprintf(&b, "Session: %s;timeout=%d\r\n", c.session, sessionTimeout)
	}
	for _, e := range extra {
		b.WriteString(e + "\r\n")
	}
	if body != "" {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n" + body)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := c.Write(b.Bytes())
	return err
}

func (c *rtspConn) request(method, uri string, hdr textproto.MIMEHeader) error {
	if method == "OPTIONS" {
		return c.reply(hdr, "200 OK", "", "Public: OPTIONS, DESCRIBE, SETUP, PLAY, GET_PARAMETER, SET_PARAMETER, TEARDOWN")
	}
	if !c.authed {
		if !c.srv.auth.CheckDigest(method, hdr.Get("Authorization")) {
			return c.reply(hdr, "401 Unauthorized", "", "WWW-Authenticate: "+c.srv.auth.Challenge(false))
		}
		c.authed = true
	}
	path := ""
	if u, err := url.Parse(uri); err == nil {
		path = strings.TrimSuffix(u.Path, "/")
	}
	switch method {
	case "DESCRIBE":
		if path != streamPath {
			return c.reply(hdr, "404 Not Found", "")
		}
		sdp, err := c.srv.hub.sdp(c.LocalAddr().(*net.TCPAddr).IP)
		if err != nil {
			return c.reply(hdr, "503 Service Unavailable", "")
		}
		return c.reply(hdr, "200 OK", sdp, "Content-Type: application/sdp", "Content-Base: "+strings.TrimSuffix(uri, "/")+"/")
	case "SETUP":
		return c.setup(path, hdr)
	case "PLAY":
		if c.session == "" {
			return c.reply(hdr, "454 Session Not Found", "")
		}
		if err := c.reply(hdr, "200 OK", "", "Range: npt=0.000-"); err != nil || c.playing {
			return err
		}
		c.playing = true
		c.client.waiting = c.client.tracks[trackVideo]
		log.Printf("rtsp: %s is playing", c.RemoteAddr())
		go c.pump()
		c.srv.hub.add(c.client)
		return nil
	case "GET_PARAMETER", "SET_PARAMETER":
		return c.reply(hdr, "200 OK", "")
	case "TEARDOWN":
		c.reply(hdr, "200 OK", "")
		return io.EOF
	}
	return c.reply(hdr, "501 Not Implemented", "")
}

func (c *rtspConn) setup(path string, hdr textproto.MIMEHeader) error {
	var track int
	switch path {
	case streamPath + "/track0":
		track = trackVideo
	case streamPath + "/track1":
		track = trackAudio
	default:
		return c.reply(hdr, "404 Not Found", "")
	}
	if c.playing {
		return c.reply(hdr, "455 Method Not Valid in This State", "")
	}
	transport := ""
	for _, t := range strings.Split(hdr.Get("Transport"), ",") {
		t = strings.TrimSpace(t)
		tcp := strings.HasPrefix(t, "RTP/AVP/TCP")
		if !tcp && (!strings.HasPrefix(t, "RTP/AVP") || strings.Contains(t, "multicast")) {
			continue
		}
		opt := map[string]string{}
		for _, o := range strings.Split(t, ";") {
			k, v, _ := strings.Cut(o, "=")
			opt[k] = v
		}
		if tcp {
			ch := 2 * track
			if first, _, _ := strings.Cut(opt["interleaved"], "-"); first != "" {
				n, err := strconv.Atoi(first)
				if err != nil || n < 0 || n > 254 {
					continue
				}
				ch = n
			}
			c.closeUDP(track)
			c.channels[track] = byte(ch)
			transport = fmt.Sprintf("RTP/AVP/TCP;unicast;interleaved=%d-%d", ch, ch+1)
			break
		}
		first, _, _ := strings.Cut(opt["client_port"], "-")
		port, err := strconv.Atoi(first)
		if err != nil || port < 1 || port > 65534 {
			continue
		}
		pair, err := listenPair(c.LocalAddr().(*net.TCPAddr).IP)
		if err != nil {
			log.Printf("rtsp: %v", err)
			continue
		}
		c.closeUDP(track)
		c.udp[track] = pair
		ip := c.RemoteAddr().(*net.TCPAddr).IP
		c.peers[track] = [2]*net.UDPAddr{{IP: ip, Port: port}, {IP: ip, Port: port + 1}}
		sp := pair[0].LocalAddr().(*net.UDPAddr).Port
		transport = fmt.Sprintf("RTP/AVP;unicast;client_port=%d-%d;server_port=%d-%d", port, port+1, sp, sp+1)
		break
	}
	if transport == "" {
		return c.reply(hdr, "461 Unsupported Transport", "")
	}
	c.client.tracks[track] = true
	log.Printf("rtsp: %s set up track %d: %s (%s)", c.RemoteAddr(), track, transport, hdr.Get("User-Agent"))
	if c.session == "" {
		id := make([]byte, 8)
		rand.Read(id)
		c.session = hex.EncodeToString(id)
	}
	return c.reply(hdr, "200 OK", "", "Transport: "+transport)
}

func (c *rtspConn) closeUDP(track int) {
	if p := c.udp[track]; p != nil {
		p[0].Close()
		p[1].Close()
		c.udp[track] = nil
	}
}

// listenPair opens an even port for RTP and the next one for RTCP.
func listenPair(ip net.IP) (*udpPair, error) {
	for range 50 {
		a, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
		if err != nil {
			return nil, err
		}
		p := a.LocalAddr().(*net.UDPAddr).Port
		if p%2 == 0 {
			if b, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: p + 1}); err == nil {
				return &udpPair{a, b}, nil
			}
		}
		a.Close()
	}
	return nil, errors.New("no free UDP port pair")
}

// pump sends queued packets until the connection ends.
func (c *rtspConn) pump() {
	bw := bufio.NewWriterSize(c.Conn, 1<<16)
	for {
		var p packet
		select {
		case <-c.done:
			return
		case p = <-c.client.queue:
		}
		c.wmu.Lock()
		c.SetWriteDeadline(time.Now().Add(writeTimeout))
		var err error
		for more := true; more && err == nil; {
			err = c.write(bw, p)
			select {
			case p = <-c.client.queue:
			default:
				more = false
			}
		}
		if err == nil {
			err = bw.Flush()
		}
		c.wmu.Unlock()
		if err != nil {
			log.Printf("rtsp: sending to %s failed: %v", c.RemoteAddr(), err)
			c.Close()
			return
		}
	}
}

func (c *rtspConn) write(bw *bufio.Writer, p packet) error {
	kind := 0
	if p.rtcp {
		kind = 1
	}
	if u := c.udp[p.track]; u != nil {
		u[kind].WriteToUDP(p.data, c.peers[p.track][kind]) // loss is normal on UDP
		return nil
	}
	bw.Write([]byte{'$', c.channels[p.track] + byte(kind), byte(len(p.data) >> 8), byte(len(p.data))})
	_, err := bw.Write(p.data)
	return err
}
