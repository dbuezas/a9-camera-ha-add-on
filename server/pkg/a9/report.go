package a9

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"time"
)

// camState is what a camera reports outside its TCP connection (#19): its MQTT "Info"
// messages and its alerts by HTTP. It is kept by UID because the TCP connection comes and goes.
type camState struct {
	mqtt    map[string]any
	mqttAt  time.Time
	alertAt time.Time

	doorbell *Doorbell // nil: not a doorbell. A new value for each alert, never changed.

	confCheck bool // it asked getA9ConfCheck, so it finds the TCP server without help

	// its MQTT connection, for CodeOpenReq
	send   func(topic string, payload []byte)
	host   string    // the address of this machine it connected to
	seenAt time.Time // last message or ping
	openAt time.Time // last CodeOpenReq sent

	// newer firmware closes the TCP connection after each stream, the last frame stays valid
	frame   []byte
	frameAt time.Time
}

// byMQTT tells if the camera gets the address of its TCP server by MQTT. Call with s.mu locked.
func (c *camState) byMQTT() bool {
	return c != nil && c.send != nil && !c.confCheck && time.Since(c.seenAt) < 30*time.Second
}

// MQTTInfoTopic is where newer firmware publishes its state (battery, SD card, PIR...)
const MQTTInfoTopic = "Naxclow/P2P/Users/Device/Info"

// not kept: secrets, and the UID that is the key already
var mqttSkip = []string{"token", "random", "devicesCode"}

// cam returns the state of a camera, made when missing. uid "" gives nil.
func (s *Server) cam(uid string) *camState {
	if uid == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cams == nil {
		s.cams = map[string]*camState{}
	}
	c := s.cams[uid]
	if c == nil {
		c = &camState{}
		s.cams[uid] = c
	}
	return c
}

func (s *Server) camReport(uid string) (mqtt map[string]any, mqttAt, alertAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cams[uid]
	if c == nil {
		return nil, time.Time{}, time.Time{}
	}
	return maps.Clone(c.mqtt), c.mqttAt, c.alertAt
}

const (
	mqttStatusTopic = "Naxclow/P2P/Users/Device/Status"
	mqttSubTopic    = "Naxclow/P2P/Users/Device/sub/" // + UID, where a camera gets commands
)

// MQTTEvent is a message a client published, or its ping (Topic ""). Send publishes to that client,
// also later.
type MQTTEvent struct {
	ClientID string
	Local    net.Addr // the address of this machine it connected to
	Topic    string
	Payload  []byte
	Send     func(topic string, payload []byte)
}

// HandleMQTT does the part of the real cloud (#18) for a camera with an MQTT connection
func (s *Server) HandleMQTT(e MQTTEvent) {
	uid := e.ClientID // the client ID of a camera is its UID
	switch e.Topic {
	case mqttStatusTopic:
		s.mqttOnline(e)
		return
	case MQTTInfoTopic:
		if uid = s.mqttInfo(e.Payload); uid == "" {
			return
		}
	}

	host := s.Host
	if a, ok := e.Local.(*net.TCPAddr); ok && host == "" {
		host = a.IP.String()
	}
	s.mu.Lock()
	c := s.cams[uid]
	// c.mqtt: it is a camera and it is ready, its state comes after its subscription
	ready := c != nil && c.mqtt != nil && host != "" && e.Send != nil
	if ready {
		c.send, c.host, c.seenAt = e.Send, host, time.Now()
	}
	s.mu.Unlock()
	if ready {
		s.openTCP(uid)
	}
}

// mqttInfo takes the state a camera published and returns its UID
func (s *Server) mqttInfo(payload []byte) string {
	var info map[string]any
	if json.Unmarshal(payload, &info) != nil {
		return ""
	}
	uid, _ := info["devicesCode"].(string)
	if uid == "" {
		return ""
	}
	if code, ok := info["code"]; ok { // an answer to a command, not the state of the camera
		s.Log.Info().Str("uid", uid).Interface("code", code).Interface("err_status", info["errStatus"]).Msg("[a9] mqtt answer")
		if n, _ := info["errStatus"].(float64); n != 0 {
			s.refused(uid)
		}
		return ""
	}
	for _, k := range mqttSkip {
		delete(info, k)
	}
	c := s.cam(uid)
	s.mu.Lock()
	changed := !reflect.DeepEqual(c.mqtt, info) // values may be nested
	c.mqtt, c.mqttAt = info, time.Now()
	s.mu.Unlock()
	if changed {
		s.notifyUID(uid)
	}
	return uid
}

// mqttOnline answers a camera that says it is online with the time
func (s *Server) mqttOnline(e MQTTEvent) {
	var msg struct {
		Device string `json:"device"`
		Status int    `json:"status"`
	}
	if json.Unmarshal(e.Payload, &msg) != nil || msg.Device == "" || msg.Status != 1 || e.Send == nil {
		return
	}
	c := s.cam(msg.Device)
	s.mu.Lock()
	c.openAt = time.Time{} // it started again, so what it got before does not count
	s.mu.Unlock()
	now := time.Now()
	_, offset := now.Zone()
	b, _ := json.Marshal(Obj{{"code", CodeTime}, {"ntpTimer", now.Unix()}, {"timeZone", offset / 3600}})
	e.Send(mqttSubTopic+msg.Device, b)
}

const (
	openRetry   = 25 * time.Second // how long a camera gets to connect
	refusedWait = 3 * time.Second
)

// refused runs when a camera does not want to connect now, because it still closes its last connection
// (after a restart of the add-on, for example). It is asked again with its next message or ping: it
// publishes its state when it is ready, about 6 s later.
func (s *Server) refused(uid string) {
	c := s.cam(uid)
	s.mu.Lock()
	c.openAt = time.Now().Add(refusedWait - openRetry)
	s.mu.Unlock()
}

// openTCP tells a camera where its TCP server is, if it is not connected. Firmware 202506101423 never
// asks getA9ConfCheck: the real cloud sends this when the app opens live view. Here the camera should
// always be connected, so this runs after everything that may change that: each message and ping of
// the camera, and the end of its TCP connection.
func (s *Server) openTCP(uid string) {
	s.mu.Lock()
	c := s.cams[uid]
	if !c.byMQTT() || s.devices[uid] != nil || time.Since(c.openAt) < openRetry {
		s.mu.Unlock()
		return
	}
	c.openAt = time.Now()
	send, host := c.send, c.host
	s.mu.Unlock()

	id := make([]byte, 16)
	_, _ = rand.Read(id)
	b, _ := json.Marshal(Obj{
		{"tcpPort", s.TCPPort},
		{"uid", uid},
		{"code", CodeOpenReq},
		{"domain", cloudDomain},
		{"host", host},
		{"pwd", cloudPwd},
		{"connectId", hex.EncodeToString(id)},
		{"userId", cloudUserID},
	})
	send(mqttSubTopic+uid, b)
}

// offline runs after the TCP connection of a camera ended and is unregistered
func (s *Server) offline(d *Device) {
	frame, at := d.LastFrame()
	s.mu.Lock()
	c := s.cams[d.UID]
	if c != nil {
		c.frame, c.frameAt = frame, at
	}
	back := c.byMQTT()
	if back && time.Since(d.ConnectedAt) > 5*time.Second {
		c.openAt = time.Time{} // it worked, so ask again now. Else wait, it may refuse for a reason.
	}
	s.mu.Unlock()
	if !back {
		d.notify()
		return
	}
	// It is back in a moment. Tell that it is gone only if it is not.
	time.AfterFunc(3*time.Second, func() {
		if s.Get(d.UID) == nil {
			d.notify()
		}
	})
	s.openTCP(d.UID)
}

const (
	// firmware 202506101423 ends the TCP connection about 6 s after a stream, and opens no new
	// stream before that
	closeWait = 8 * time.Second
	dialWait  = 12 * time.Second
)

// reachable tells if a stream can open: the camera is connected, or it is about to reconnect
func (s *Server) reachable(uid string) (addr string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.devices[uid]; d != nil {
		return d.RemoteAddr(), true
	}
	return "", s.cams[uid].byMQTT()
}

// deviceForStream waits for a camera that is about to reconnect, until stop
func (s *Server) deviceForStream(uid string, stop <-chan struct{}) *Device {
	timeout := time.After(dialWait)
	for {
		s.mu.Lock()
		d, wait := s.devices[uid], s.cams[uid].byMQTT()
		s.mu.Unlock()
		if !wait || d != nil && !d.closing() {
			return d
		}
		select {
		case <-stop:
			return nil
		case <-timeout:
			return d
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// alert records an alert of a camera. The UID comes from the form in the body (firmware
// 202603171457) or the query, else from the IP of a connected camera. It returns the UID,
// "" when unknown.
func (s *Server) alert(r *http.Request, body []byte) string {
	form, _ := url.ParseQuery(string(body))
	uid := cmp.Or(form.Get("devicesCode"), r.URL.Query().Get("devicesCode"))
	if uid == "" {
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		for _, d := range s.Devices() {
			if d.ip != nil && d.ip.String() == ip {
				uid = d.UID
			}
		}
	}
	c := s.cam(uid)
	if c == nil {
		return ""
	}
	s.mu.Lock()
	c.alertAt = time.Now()
	s.mu.Unlock()
	s.notifyUID(uid)
	return uid
}

func (s *Server) notifyUID(uid string) {
	if d := s.Get(uid); d != nil {
		d.notify()
	}
}
