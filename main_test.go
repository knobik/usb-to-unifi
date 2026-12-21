package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFindCameras(t *testing.T) {
	sys := t.TempDir()
	write := func(path, s string) {
		p := filepath.Join(sys, path)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	node := func(n, index int, name, device string) {
		dir := fmt.Sprintf("class/video4linux/video%d/", n)
		write(dir+"index", fmt.Sprint(index))
		write(dir+"name", name)
		if err := os.Symlink(filepath.Join(sys, device), filepath.Join(sys, dir, "device")); err != nil {
			t.Fatal(err)
		}
	}
	write("devices/usb1/1-2/idVendor", "046d")
	write("devices/usb1/1-2/1-2:1.0/x", "")
	os.MkdirAll(filepath.Join(sys, "devices/usb1/1-2/1-2:1.2/sound/card3"), 0o755)
	write("devices/usb1/1-3/idVendor", "1234")
	write("devices/usb1/1-3/1-3:1.0/x", "")
	write("devices/platform/codec/x", "")
	node(10, 0, "Second", "devices/usb1/1-3/1-3:1.0")
	node(0, 0, "bcm2835-codec", "devices/platform/codec")
	node(2, 0, "Webcam", "devices/usb1/1-2/1-2:1.0")
	node(3, 1, "Webcam", "devices/usb1/1-2/1-2:1.0")

	got := fmt.Sprint(findCameras(sys))
	want := fmt.Sprint([]Camera{{"/dev/video2", "Webcam", "plughw:3,0"}, {"/dev/video10", "Second", ""}})
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestFormats(t *testing.T) {
	const p = "[video4linux2,v4l2 @ 0x55d0c8a0] "
	const raw = p + "Raw       :     yuyv422 :           YUYV 4:2:2 : 640x480 1280x720\n"
	const mjpeg = p + "Compressed:       mjpeg :          Motion-JPEG : 640x480 1280x720 1920x1080\n"
	const h264 = p + "Compressed:        h264 :                H.264 : 1920x1080\n"
	for _, tc := range []struct {
		name, out string
		w, h      int
		want      Format
	}{
		{"prefers mjpeg", raw + mjpeg + h264, 1280, 720, Format{"mjpeg", true, 1280, 720}},
		{"closest size", mjpeg, 1900, 1000, Format{"mjpeg", true, 1920, 1080}},
		{"raw before h264", h264 + raw, 1920, 1080, Format{"yuyv422", false, 1280, 720}},
		{"h264 only", h264, 640, 480, Format{"h264", true, 1920, 1080}},
		{"unsupported skipped", p + "Compressed: Unsupported :  Z16 : 640x480\n" + raw, 640, 480, Format{"yuyv422", false, 640, 480}},
		{"size range", p + "Raw       :     yuyv422 :           YUYV 4:2:2 : {32-800, 2}x{32-600, 2}\n", 1280, 480, Format{"yuyv422", false, 800, 480}},
	} {
		got := chooseFormat(parseFormats(tc.out, tc.w, tc.h), tc.w, tc.h)
		if got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if len(parseFormats("/dev/video0: Permission denied", 1, 1)) != 0 {
		t.Error("found a format in an error message")
	}
}

func digestHeader(challenge, method, user, pass string) string {
	f := map[string]string{}
	for _, m := range digestField.FindAllStringSubmatch(challenge, -1) {
		f[m[1]] = m[2] + m[3]
	}
	ha1, ha2 := md5hex(user+":"+f["realm"]+":"+pass), md5hex(method+":/x")
	if f["qop"] == "" {
		return fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="/x", response="%s"`,
			user, f["realm"], f["nonce"], md5hex(ha1+":"+f["nonce"]+":"+ha2))
	}
	return fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="/x", qop=auth, nc=00000001, cnonce="abc", response="%s"`,
		user, f["realm"], f["nonce"], md5hex(ha1+":"+f["nonce"]+":00000001:abc:auth:"+ha2))
}

func TestDigest(t *testing.T) {
	a := NewAuth("admin", "secret")
	for _, qop := range []bool{false, true} {
		ch := a.Challenge(qop)
		if !a.CheckDigest("GET", digestHeader(ch, "GET", "admin", "secret")) {
			t.Errorf("qop=%v: right password refused", qop)
		}
		if a.CheckDigest("GET", digestHeader(ch, "GET", "admin", "wrong")) || a.CheckDigest("GET", digestHeader(ch, "GET", "bob", "secret")) {
			t.Errorf("qop=%v: wrong login accepted", qop)
		}
		if a.CheckDigest("PLAY", digestHeader(ch, "GET", "admin", "secret")) {
			t.Error("login for another method accepted")
		}
	}
	if a.CheckDigest("GET", digestHeader(NewAuth("admin", "secret").Challenge(true), "GET", "admin", "secret")) {
		t.Error("foreign nonce accepted")
	}
	if a.nonceValid(a.nonce(time.Now().Add(-2 * nonceLifetime))) {
		t.Error("expired nonce accepted")
	}
	if a.CheckDigest("GET", "") || a.CheckDigest("GET", "Digest ") {
		t.Error("empty login accepted")
	}
}

func token(pass string, at time.Time) (digest, nonce, created string) {
	created = at.UTC().Format(time.RFC3339)
	h := sha1.Sum([]byte("0123456789" + created + pass))
	return base64.StdEncoding.EncodeToString(h[:]), base64.StdEncoding.EncodeToString([]byte("0123456789")), created
}

func soap(op, pass string) string {
	d, n, c := token(pass, time.Now())
	return `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Header><Security><UsernameToken><Username>admin</Username>` +
		`<Password>` + d + `</Password><Nonce>` + n + `</Nonce><Created>` + c + `</Created></UsernameToken></Security></s:Header>` +
		`<s:Body><x:` + op + ` xmlns:x="urn:x"/></s:Body></s:Envelope>`
}

func testONVIF(audio bool) *ONVIF {
	hub := NewHub(1280, 720)
	hub.Start(1280, 720, audio)
	mac, _ := net.ParseMAC("02:00:00:00:00:01")
	return NewONVIF(Config{Name: `A <"&> B`, FPS: 30, Bitrate: 3000, HTTPPort: 8080, RTSPPort: 8554,
		IP: net.IPv4(10, 0, 0, 5), Iface: &net.Interface{Name: "eth0", MTU: 1500, HardwareAddr: mac}}, hub, NewAuth("admin", "secret"))
}

func TestToken(t *testing.T) {
	a := NewAuth("admin", "secret")
	d, n, c := token("secret", time.Now())
	if !a.CheckToken("admin", d, n, c) {
		t.Error("right password refused")
	}
	if a.CheckToken("bob", d, n, c) {
		t.Error("wrong user accepted")
	}
	d, n, c = token("secret", time.Now().Add(-time.Hour))
	if a.CheckToken("admin", d, n, c) {
		t.Error("old token accepted")
	}
}

func TestSOAP(t *testing.T) {
	calls := strings.Fields(`GetSystemDateAndTime GetCapabilities GetServices GetDeviceInformation GetNetworkInterfaces
		GetHostname GetScopes GetProfiles GetProfile GetVideoSources GetAudioSources GetVideoSourceConfigurations
		GetVideoSourceConfiguration GetVideoEncoderConfigurations GetVideoEncoderConfiguration
		GetVideoEncoderConfigurationOptions GetAudioSourceConfigurations GetAudioEncoderConfigurations GetStreamUri GetSnapshotUri`)
	post := func(o *ONVIF, op, pass string) (int, string) {
		w := httptest.NewRecorder()
		o.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/onvif/device_service", strings.NewReader(soap(op, pass))))
		return w.Code, w.Body.String()
	}
	for _, audio := range []bool{false, true} {
		o := testONVIF(audio)
		for _, op := range calls {
			code, body := post(o, op, "secret")
			if code != 200 || !strings.Contains(body, op+"Response>") || strings.Contains(body, "%!") {
				t.Errorf("%s: %d %s", op, code, body)
			}
			d := xml.NewDecoder(strings.NewReader(body))
			for {
				if _, err := d.Token(); err == io.EOF {
					break
				} else if err != nil {
					t.Errorf("%s: %v", op, err)
					break
				}
			}
			if code, _ := post(o, op, "wrong"); (code == 200) != public[op] {
				t.Errorf("%s with a wrong password: %d", op, code)
			}
		}
		if _, body := post(o, "GetProfiles", "secret"); strings.Contains(body, "AAC") != audio {
			t.Errorf("audio=%v not reflected in the profile", audio)
		}
		if code, body := post(o, "GetNonsense", "secret"); code != 500 || !strings.Contains(body, "ActionNotSupported") {
			t.Errorf("unknown call: %d", code)
		}
	}
}

func TestProbeMatch(t *testing.T) {
	o := testONVIF(true)
	probe := func(body string) string {
		return o.probeMatch([]byte(`<e:Envelope xmlns:e="e"><e:Header><MessageID>uuid:1</MessageID></e:Header><e:Body>` + body + `</e:Body></e:Envelope>`))
	}
	for _, b := range []string{"<Probe/>", "<Probe><Types>dn:NetworkVideoTransmitter</Types></Probe>"} {
		r := probe(b)
		if !strings.Contains(r, "RelatesTo>uuid:1<") || !strings.Contains(r, "http://10.0.0.5:8080/onvif/device_service") || !strings.Contains(r, o.uuid) {
			t.Errorf("%s: %s", b, r)
		}
	}
	for _, b := range []string{"<Probe><Types>x:Printer</Types></Probe>", "<Hello/>", "<"} {
		if probe(b) != "" {
			t.Errorf("answered %s", b)
		}
	}
	if o.uuid != testONVIF(false).uuid {
		t.Error("UUID is not stable")
	}
}

func rtpPacket(ts uint32, payload ...byte) []byte {
	b := make([]byte, 12, 12+len(payload))
	b[0], b[1] = 0x80, payloadVideo
	binary.BigEndian.PutUint32(b[4:], ts)
	return append(b, payload...)
}

func TestHubStartsAtKeyframe(t *testing.T) {
	h := NewHub(1280, 720)
	c := &client{tracks: [2]bool{true, true}, queue: make(chan packet, 10), close: func() {}}
	h.add(c)
	h.Packet(trackVideo, rtpPacket(0, 0x61, 1))
	h.Packet(trackAudio, rtpPacket(0, 1))
	if len(c.queue) != 0 {
		t.Fatal("sent packets before a keyframe")
	}
	h.Packet(trackVideo, rtpPacket(3000, 24, 0, 4, 0x67, 77, 64, 31, 0, 2, 0x68, 1)) // STAP-A: SPS, PPS
	select {
	case <-h.ready:
	default:
		t.Fatal("parameter sets not found")
	}
	sdp, err := h.sdp(net.IPv4(10, 0, 0, 5))
	if err != nil || !strings.Contains(sdp, "profile-level-id=4D401F") || strings.Contains(sdp, "%!") {
		t.Errorf("%v %s", err, sdp)
	}
	var got []bool
	for len(c.queue) > 0 {
		got = append(got, (<-c.queue).rtcp)
	}
	if fmt.Sprint(got) != "[true true false]" {
		t.Errorf("want two sender reports, then the keyframe; got %v", got)
	}
}

func TestSDPAudio(t *testing.T) {
	h := NewHub(1280, 720)
	h.Start(1280, 720, true)
	h.Packet(trackVideo, rtpPacket(0, 24, 0, 4, 0x67, 77, 64, 31, 0, 2, 0x68, 1))
	sdp, err := h.sdp(net.IPv4(10, 0, 0, 5))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"a=rtpmap:97 MPEG4-GENERIC/48000/1\r\n", ";config=1188\r\n", "a=control:track0\r\n", "a=control:track1\r\n"} {
		if !strings.Contains(sdp, want) {
			t.Errorf("%q is missing from %s", want, sdp)
		}
	}
}

func TestSlowClientResumesAtKeyframe(t *testing.T) {
	h := NewHub(1280, 720)
	c := &client{tracks: [2]bool{true, false}, queue: make(chan packet, 1), close: func() {}}
	h.add(c)
	c.waiting = false // as after its first keyframe
	h.Packet(trackVideo, rtpPacket(0, 0x61, 1))
	h.Packet(trackVideo, rtpPacket(0, 0x61, 2))
	if !c.waiting {
		t.Error("client with a full queue should wait for a keyframe")
	}
}

func TestClock(t *testing.T) {
	const rate = 90000
	var k clock
	start := time.Now()
	// Two days of video, over several timestamp wraps, always 50 ms late.
	ts := uint32(0xfffff000)
	now := start
	for range 2 * 86400 {
		now = now.Add(time.Second)
		ts += rate
		k.update(now, rate, rtpPacket(ts))
	}
	r := k.report(start, now.Add(500*time.Millisecond), rate)
	if d := int32(binary.BigEndian.Uint32(r[16:]) - (ts + rate/2)); d < -90 || d > 90 {
		t.Errorf("report is off by %d units", d)
	}
	// One late packet must not move the clock.
	k.update(now.Add(1900*time.Millisecond), rate, rtpPacket(ts+rate))
	r = k.report(start, now.Add(1900*time.Millisecond), rate)
	if d := int32(binary.BigEndian.Uint32(r[16:]) - (ts + rate*19/10)); d < -90 || d > 90 {
		t.Errorf("late packet moved the clock by %d units", d)
	}
}

func TestAnnexB(t *testing.T) {
	h := NewHub(1280, 720)
	end := rtpPacket(0, 28, 0x45, 4) // last fragment
	end[1] |= 0x80
	for _, p := range [][]byte{
		rtpPacket(0, 0x61, 9), // not part of a keyframe
		rtpPacket(0, 24, 0, 4, 0x67, 77, 64, 31, 0, 2, 0x68, 1),
		rtpPacket(0, 0x7c, 0x85, 2), rtpPacket(0, 0x7c, 0x05, 3), end,
	} {
		if h.Keyframe() != nil {
			t.Fatal("keyframe reported before it was complete")
		}
		h.Packet(trackVideo, p)
	}
	want := []byte{0, 0, 0, 1, 0x67, 77, 64, 31, 0, 0, 0, 1, 0x68, 1, 0, 0, 0, 1, 0x65, 2, 3, 4}
	if got := h.Keyframe(); !bytes.Equal(got, want) {
		t.Errorf("got % x", got)
	}
}
