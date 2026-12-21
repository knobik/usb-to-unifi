package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	devicePath   = "/onvif/device_service"
	mediaPath    = "/onvif/media_service"
	snapshotPath = "/snapshot.jpg"
)

// ONVIF answers discovery and the device and media service calls that
// Protect needs to adopt a camera.
type ONVIF struct {
	cfg  Config
	hub  *Hub
	auth *Auth
	uuid string // derived from the MAC, so it survives restarts

	snapMu   sync.Mutex
	snapFrom []byte // keyframe that snap was made from
	snap     []byte
}

func NewONVIF(cfg Config, hub *Hub, auth *Auth) *ONVIF {
	h := sha1.Sum([]byte("unifi-usb " + cfg.Iface.HardwareAddr.String()))
	return &ONVIF{cfg: cfg, hub: hub, auth: auth, uuid: formatUUID(h[:16], 5)}
}

func formatUUID(b []byte, version byte) string {
	b[6], b[8] = b[6]&0x0f|version<<4, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func randomUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return formatUUID(b, 4)
}

func (o *ONVIF) url(path string) string {
	return fmt.Sprintf("http://%s:%d%s", o.cfg.IP, o.cfg.HTTPPort, path)
}

func (o *ONVIF) streamURL() string {
	return fmt.Sprintf("rtsp://%s:%d%s", o.cfg.IP, o.cfg.RTSPPort, streamPath)
}

func esc(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// ---- HTTP ----

func (o *ONVIF) ListenHTTP() error {
	srv := &http.Server{
		Addr:         fmt.Sprintf("%s:%d", o.cfg.IP, o.cfg.HTTPPort),
		Handler:      o,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}
	return srv.ListenAndServe()
}

func (o *ONVIF) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == snapshotPath && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		o.serveSnapshot(w, r)
	case strings.HasPrefix(r.URL.Path, "/onvif/") && r.Method == http.MethodPost:
		o.serveSOAP(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (o *ONVIF) serveSnapshot(w http.ResponseWriter, r *http.Request) {
	if !o.auth.CheckDigest(r.Method, r.Header.Get("Authorization")) {
		w.Header().Set("WWW-Authenticate", o.auth.Challenge(true))
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	img, err := o.snapshot(r.Context())
	if err != nil {
		log.Printf("snapshot: %v", err)
		http.Error(w, "no picture yet", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(img)
}

// snapshot decodes the latest keyframe, once however many clients ask.
func (o *ONVIF) snapshot(ctx context.Context) ([]byte, error) {
	o.snapMu.Lock()
	defer o.snapMu.Unlock()
	key := o.hub.Keyframe()
	if key == nil {
		return nil, errors.New("no picture yet")
	}
	if !bytes.Equal(key, o.snapFrom) {
		img, err := decodeJPEG(ctx, key)
		if err != nil {
			return nil, err
		}
		o.snapFrom, o.snap = key, img
	}
	return o.snap, nil
}

type envelope struct {
	Header struct {
		MessageID string `xml:"MessageID"`
		Security  *struct {
			Token struct {
				Username string
				Password string
				Nonce    string
				Created  string
			} `xml:"UsernameToken"`
		}
	}
	Body struct {
		Call struct {
			XMLName xml.Name
			Types   string
		} `xml:",any"`
	}
}

// These work without a login, as the ONVIF core specification requires:
// clients need the clock to compute a login in the first place.
var public = map[string]bool{
	"GetSystemDateAndTime": true, "GetCapabilities": true, "GetServices": true, "GetServiceCapabilities": true,
}

const envelopeStart = `<?xml version="1.0" encoding="UTF-8"?>` +
	`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tds="http://www.onvif.org/ver10/device/wsdl"` +
	` xmlns:trt="http://www.onvif.org/ver10/media/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema"` +
	` xmlns:ter="http://www.onvif.org/ver10/error"><s:Body>`

func (o *ONVIF) serveSOAP(w http.ResponseWriter, r *http.Request) {
	send := func(status int, body string) {
		w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
		w.WriteHeader(status)
		io.WriteString(w, envelopeStart+body+`</s:Body></s:Envelope>`)
	}
	fault := func(status int, code, subcode, reason string) {
		send(status, fmt.Sprintf(`<s:Fault><s:Code><s:Value>s:%s</s:Value><s:Subcode><s:Value>ter:%s</s:Value></s:Subcode></s:Code>`+
			`<s:Reason><s:Text xml:lang="en">%s</s:Text></s:Reason></s:Fault>`, code, subcode, esc(reason)))
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<18))
	var env envelope
	if err == nil {
		err = xml.Unmarshal(data, &env)
	}
	call := env.Body.Call.XMLName.Local
	if err != nil || call == "" {
		fault(http.StatusBadRequest, "Sender", "WellFormed", "malformed request")
		return
	}
	if !public[call] {
		ok := o.auth.CheckDigest(r.Method, r.Header.Get("Authorization"))
		if sec := env.Header.Security; !ok && sec != nil {
			ok = o.auth.CheckToken(sec.Token.Username, sec.Token.Password, sec.Token.Nonce, sec.Token.Created)
			if !ok {
				log.Printf("onvif: %s from %s: wrong login, or its clock is more than %s off", call, r.RemoteAddr, maxClockSkew)
			}
		}
		if !ok {
			w.Header().Set("WWW-Authenticate", o.auth.Challenge(true))
			fault(http.StatusUnauthorized, "Sender", "NotAuthorized", "sender not authorized")
			return
		}
	}
	body, prefix := o.answer(call)
	if prefix == "" {
		log.Printf("onvif: unsupported call %s from %s (please report if adoption fails)", call, r.RemoteAddr)
		fault(http.StatusInternalServerError, "Receiver", "ActionNotSupported", call+" is not supported")
		return
	}
	log.Printf("onvif: %s from %s", call, r.RemoteAddr)
	send(http.StatusOK, fmt.Sprintf("<%s:%sResponse>%s</%[1]s:%[2]sResponse>", prefix, call, body))
}

// answer returns a call's response content and namespace prefix, which is
// empty for calls that are not supported.
func (o *ONVIF) answer(call string) (body, prefix string) {
	width, height, audio := o.hub.Format()
	uri := func(u string) string {
		return `<trt:MediaUri><tt:Uri>` + esc(u) + `</tt:Uri><tt:InvalidAfterConnect>false</tt:InvalidAfterConnect>` +
			`<tt:InvalidAfterReboot>false</tt:InvalidAfterReboot><tt:Timeout>PT0S</tt:Timeout></trt:MediaUri>`
	}
	switch call {
	// Device service
	case "GetSystemDateAndTime":
		t := time.Now().UTC()
		return fmt.Sprintf(`<tds:SystemDateAndTime><tt:DateTimeType>NTP</tt:DateTimeType><tt:DaylightSavings>false</tt:DaylightSavings>`+
			`<tt:TimeZone><tt:TZ>UTC0</tt:TZ></tt:TimeZone><tt:UTCDateTime><tt:Time><tt:Hour>%d</tt:Hour><tt:Minute>%d</tt:Minute>`+
			`<tt:Second>%d</tt:Second></tt:Time><tt:Date><tt:Year>%d</tt:Year><tt:Month>%d</tt:Month><tt:Day>%d</tt:Day></tt:Date>`+
			`</tt:UTCDateTime></tds:SystemDateAndTime>`, t.Hour(), t.Minute(), t.Second(), t.Year(), int(t.Month()), t.Day()), "tds"
	case "GetCapabilities":
		return fmt.Sprintf(`<tds:Capabilities><tt:Device><tt:XAddr>%s</tt:XAddr></tt:Device><tt:Media><tt:XAddr>%s</tt:XAddr>`+
			`<tt:StreamingCapabilities><tt:RTPMulticast>false</tt:RTPMulticast><tt:RTP_TCP>true</tt:RTP_TCP>`+
			`<tt:RTP_RTSP_TCP>true</tt:RTP_RTSP_TCP></tt:StreamingCapabilities></tt:Media></tds:Capabilities>`,
			o.url(devicePath), o.url(mediaPath)), "tds"
	case "GetServices":
		svc := func(ns, path string) string {
			return `<tds:Service><tds:Namespace>` + ns + `</tds:Namespace><tds:XAddr>` + o.url(path) +
				`</tds:XAddr><tds:Version><tt:Major>2</tt:Major><tt:Minor>5</tt:Minor></tds:Version></tds:Service>`
		}
		return svc("http://www.onvif.org/ver10/device/wsdl", devicePath) +
			svc("http://www.onvif.org/ver10/media/wsdl", mediaPath), "tds"
	case "GetDeviceInformation":
		serial := strings.ToUpper(strings.ReplaceAll(o.cfg.Iface.HardwareAddr.String(), ":", ""))
		return `<tds:Manufacturer>unifi-usb</tds:Manufacturer><tds:Model>` + esc(o.cfg.Name) + `</tds:Model>` +
			`<tds:FirmwareVersion>0.1.0</tds:FirmwareVersion><tds:SerialNumber>` + serial + `</tds:SerialNumber>` +
			`<tds:HardwareId>unifi-usb</tds:HardwareId>`, "tds"
	case "GetNetworkInterfaces":
		return fmt.Sprintf(`<tds:NetworkInterfaces token="eth0"><tt:Enabled>true</tt:Enabled><tt:Info><tt:Name>eth0</tt:Name>`+
			`<tt:HwAddress>%s</tt:HwAddress><tt:MTU>%d</tt:MTU></tt:Info><tt:IPv4><tt:Enabled>true</tt:Enabled><tt:Config>`+
			`<tt:Manual><tt:Address>%s</tt:Address><tt:PrefixLength>24</tt:PrefixLength></tt:Manual><tt:DHCP>false</tt:DHCP>`+
			`</tt:Config></tt:IPv4></tds:NetworkInterfaces>`, o.cfg.Iface.HardwareAddr, o.cfg.Iface.MTU, o.cfg.IP), "tds"
	case "GetHostname":
		return `<tds:HostnameInformation><tt:FromDHCP>false</tt:FromDHCP><tt:Name>unifi-usb</tt:Name></tds:HostnameInformation>`, "tds"
	case "GetScopes":
		var b strings.Builder
		for _, s := range o.scopes() {
			b.WriteString(`<tds:Scopes><tt:ScopeDef>Fixed</tt:ScopeDef><tt:ScopeItem>` + esc(s) + `</tt:ScopeItem></tds:Scopes>`)
		}
		return b.String(), "tds"

	// Media service
	case "GetProfiles":
		return `<trt:Profiles token="main" fixed="true">` + o.profile(width, height, audio) + `</trt:Profiles>`, "trt"
	case "GetProfile":
		return `<trt:Profile token="main" fixed="true">` + o.profile(width, height, audio) + `</trt:Profile>`, "trt"
	case "GetVideoSources":
		return fmt.Sprintf(`<trt:VideoSources token="video"><tt:Framerate>%d</tt:Framerate><tt:Resolution><tt:Width>%d</tt:Width>`+
			`<tt:Height>%d</tt:Height></tt:Resolution></trt:VideoSources>`, o.cfg.FPS, width, height), "trt"
	case "GetAudioSources":
		if !audio {
			return "", "trt"
		}
		return fmt.Sprintf(`<trt:AudioSources token="audio"><tt:Channels>%d</tt:Channels></trt:AudioSources>`, audioChannels), "trt"
	case "GetVideoSourceConfigurations":
		return videoSource("trt:Configurations", width, height), "trt"
	case "GetVideoSourceConfiguration":
		return videoSource("trt:Configuration", width, height), "trt"
	case "GetVideoEncoderConfigurations":
		return o.videoEncoder("trt:Configurations", width, height), "trt"
	case "GetVideoEncoderConfiguration":
		return o.videoEncoder("trt:Configuration", width, height), "trt"
	case "GetVideoEncoderConfigurationOptions":
		return fmt.Sprintf(`<trt:Options><tt:QualityRange><tt:Min>1</tt:Min><tt:Max>5</tt:Max></tt:QualityRange><tt:H264>`+
			`<tt:ResolutionsAvailable><tt:Width>%d</tt:Width><tt:Height>%d</tt:Height></tt:ResolutionsAvailable>`+
			`<tt:GovLengthRange><tt:Min>%d</tt:Min><tt:Max>%[3]d</tt:Max></tt:GovLengthRange>`+
			`<tt:FrameRateRange><tt:Min>%[4]d</tt:Min><tt:Max>%[4]d</tt:Max></tt:FrameRateRange>`+
			`<tt:EncodingIntervalRange><tt:Min>1</tt:Min><tt:Max>1</tt:Max></tt:EncodingIntervalRange>`+
			`<tt:H264ProfilesSupported>Main</tt:H264ProfilesSupported></tt:H264></trt:Options>`, width, height, o.cfg.GOP(), o.cfg.FPS), "trt"
	case "GetAudioSourceConfigurations":
		if !audio {
			return "", "trt"
		}
		return audioSource("trt:Configurations"), "trt"
	case "GetAudioEncoderConfigurations":
		if !audio {
			return "", "trt"
		}
		return audioEncoder("trt:Configurations"), "trt"
	case "GetStreamUri":
		return uri(o.streamURL()), "trt"
	case "GetSnapshotUri":
		return uri(o.url(snapshotPath)), "trt"
	}
	return "", ""
}

func (o *ONVIF) profile(w, h int, audio bool) string {
	// The schema fixes this order.
	s := `<tt:Name>Main</tt:Name>` + videoSource("tt:VideoSourceConfiguration", w, h)
	if audio {
		s += audioSource("tt:AudioSourceConfiguration")
	}
	s += o.videoEncoder("tt:VideoEncoderConfiguration", w, h)
	if audio {
		s += audioEncoder("tt:AudioEncoderConfiguration")
	}
	return s
}

const noMulticast = `<tt:Multicast><tt:Address><tt:Type>IPv4</tt:Type><tt:IPv4Address>0.0.0.0</tt:IPv4Address></tt:Address>` +
	`<tt:Port>0</tt:Port><tt:TTL>0</tt:TTL><tt:AutoStart>false</tt:AutoStart></tt:Multicast><tt:SessionTimeout>PT60S</tt:SessionTimeout>`

func videoSource(tag string, w, h int) string {
	return fmt.Sprintf(`<%s token="video_config"><tt:Name>Video</tt:Name><tt:UseCount>1</tt:UseCount><tt:SourceToken>video</tt:SourceToken>`+
		`<tt:Bounds x="0" y="0" width="%d" height="%d"/></%[1]s>`, tag, w, h)
}

func (o *ONVIF) videoEncoder(tag string, w, h int) string {
	return fmt.Sprintf(`<%s token="video_encoder"><tt:Name>H264</tt:Name><tt:UseCount>1</tt:UseCount><tt:Encoding>H264</tt:Encoding>`+
		`<tt:Resolution><tt:Width>%d</tt:Width><tt:Height>%d</tt:Height></tt:Resolution><tt:Quality>4</tt:Quality>`+
		`<tt:RateControl><tt:FrameRateLimit>%d</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval>`+
		`<tt:BitrateLimit>%d</tt:BitrateLimit></tt:RateControl><tt:H264><tt:GovLength>%d</tt:GovLength>`+
		`<tt:H264Profile>Main</tt:H264Profile></tt:H264>%s</%[1]s>`, tag, w, h, o.cfg.FPS, o.cfg.Bitrate, o.cfg.GOP(), noMulticast)
}

func audioSource(tag string) string {
	return fmt.Sprintf(`<%s token="audio_config"><tt:Name>Audio</tt:Name><tt:UseCount>1</tt:UseCount>`+
		`<tt:SourceToken>audio</tt:SourceToken></%[1]s>`, tag)
}

func audioEncoder(tag string) string {
	return fmt.Sprintf(`<%s token="audio_encoder"><tt:Name>AAC</tt:Name><tt:UseCount>1</tt:UseCount><tt:Encoding>AAC</tt:Encoding>`+
		`<tt:Bitrate>%d</tt:Bitrate><tt:SampleRate>%d</tt:SampleRate>%s</%[1]s>`, tag, audioKbps, audioRate/1000, noMulticast)
}

func (o *ONVIF) scopes() []string {
	const p = "onvif://www.onvif.org/"
	return []string{p + "type/video_encoder", p + "Profile/Streaming", p + "hardware/unifi-usb",
		p + "name/" + strings.ReplaceAll(o.cfg.Name, " ", "_"), p + "location/"}
}

// ---- WS-Discovery ----

func (o *ONVIF) ListenDiscovery() error {
	conn, err := net.ListenMulticastUDP("udp4", o.cfg.Iface, &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 3702})
	if err != nil {
		return fmt.Errorf("discovery: %w", err)
	}
	// Replies must come from the camera's own address, not the multicast one.
	out, err := net.ListenUDP("udp4", &net.UDPAddr{IP: o.cfg.IP})
	if err != nil {
		return fmt.Errorf("discovery: %w", err)
	}
	buf := make([]byte, 65536)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			return fmt.Errorf("discovery: %w", err)
		}
		if reply := o.probeMatch(buf[:n]); reply != "" {
			log.Printf("onvif: discovery probe from %s", from)
			out.WriteToUDP([]byte(reply), from)
		}
	}
}

// probeMatch answers a discovery probe, or returns "" for anything else.
func (o *ONVIF) probeMatch(msg []byte) string {
	var env envelope
	if xml.Unmarshal(msg, &env) != nil || env.Body.Call.XMLName.Local != "Probe" {
		return ""
	}
	if t := env.Body.Call.Types; strings.TrimSpace(t) != "" &&
		!strings.Contains(t, "NetworkVideoTransmitter") && !strings.Contains(t, "Device") {
		return ""
	}
	return `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"` +
		` xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery"` +
		` xmlns:dn="http://www.onvif.org/ver10/network/wsdl"><s:Header><a:MessageID>uuid:` + randomUUID() + `</a:MessageID>` +
		`<a:RelatesTo>` + esc(strings.TrimSpace(env.Header.MessageID)) + `</a:RelatesTo>` +
		`<a:To s:mustUnderstand="true">http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</a:To>` +
		`<a:Action s:mustUnderstand="true">http://schemas.xmlsoap.org/ws/2005/04/discovery/ProbeMatches</a:Action></s:Header>` +
		`<s:Body><d:ProbeMatches><d:ProbeMatch><a:EndpointReference><a:Address>urn:uuid:` + o.uuid + `</a:Address></a:EndpointReference>` +
		`<d:Types>dn:NetworkVideoTransmitter</d:Types><d:Scopes>` + esc(strings.Join(o.scopes(), " ")) + `</d:Scopes>` +
		`<d:XAddrs>` + o.url(devicePath) + `</d:XAddrs><d:MetadataVersion>1</d:MetadataVersion>` +
		`</d:ProbeMatch></d:ProbeMatches></s:Body></s:Envelope>`
}
