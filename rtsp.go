package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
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
)

type RTSPServer struct {
	hub  *Hub
	auth *Auth
}

func (s *RTSPServer) Listen(ip net.IP, port int) error {
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip, Port: port})
	if err != nil {
		return err
	}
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
	if n := atoi(hdr.Get("Content-Length")); n > 0 {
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
	case streamPath + "/" + trackName(trackVideo):
		track = trackVideo
	case streamPath + "/" + trackName(trackAudio):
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
