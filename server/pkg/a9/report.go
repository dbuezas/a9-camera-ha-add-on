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

	confCheck bool      // it asked getA9ConfCheck, so it finds the TCP server without help
	openAt    time.Time // last CodeOpenReq sent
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

// HandleMQTT takes a message a camera published. Only MQTTInfoTopic is used.
func (s *Server) HandleMQTT(topic string, payload []byte) {
	if topic != MQTTInfoTopic {
		return
	}
	var info map[string]any
	if json.Unmarshal(payload, &info) != nil {
		return
	}
	uid, _ := info["devicesCode"].(string)
	if uid == "" {
		return
	}
	if code, ok := info["code"]; ok { // an answer to a command, not the state of the camera
		s.Log.Info().Str("uid", uid).Interface("code", code).Interface("err_status", info["errStatus"]).Msg("[a9] mqtt answer")
		return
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
}

const (
	mqttStatusTopic = "Naxclow/P2P/Users/Device/Status"
	mqttSubTopic    = "Naxclow/P2P/Users/Device/sub/" // + UID, where a camera gets commands
)

// MQTTMessage is one to publish to a camera
type MQTTMessage struct {
	Topic   string
	Payload []byte
}

// ReplyMQTT does the part of the real cloud (#18). Call it for each message a camera published, after
// HandleMQTT, and for each of its pings (topic ""). local is the address the camera connected to.
func (s *Server) ReplyMQTT(clientID string, local net.Addr, topic string, payload []byte) []MQTTMessage {
	uid, body := clientID, []byte(nil) // the client ID of a camera is its UID
	if topic == mqttStatusTopic {
		uid, body = s.mqttTime(payload)
	} else {
		body = s.mqttOpen(uid, local)
	}
	if body == nil {
		return nil
	}
	return []MQTTMessage{{mqttSubTopic + uid, body}}
}

// mqttTime is the answer to a camera that says it is online
func (s *Server) mqttTime(payload []byte) (string, []byte) {
	var msg struct {
		Device string `json:"device"`
		Status int    `json:"status"`
	}
	if json.Unmarshal(payload, &msg) != nil || msg.Device == "" || msg.Status != 1 {
		return "", nil
	}
	if c := s.cam(msg.Device); c != nil {
		s.mu.Lock()
		c.openAt = time.Time{} // it started again, so what it got before does not count
		s.mu.Unlock()
	}
	now := time.Now()
	_, offset := now.Zone()
	b, _ := json.Marshal(Obj{{"code", CodeTime}, {"ntpTimer", now.Unix()}, {"timeZone", offset / 3600}})
	return msg.Device, b
}

// openRetry is how long a camera gets to connect. It pings every 10 s, so that is the step.
const openRetry = 25 * time.Second

// mqttOpen tells a camera where its TCP server is. Firmware 202506101423 never asks getA9ConfCheck:
// the real cloud sends this when the app opens live view. Here the camera should always be
// connected, so it is sent again as long as it is not.
func (s *Server) mqttOpen(uid string, local net.Addr) []byte {
	host := s.Host
	if a, ok := local.(*net.TCPAddr); ok && host == "" {
		host = a.IP.String()
	}
	s.mu.Lock()
	c := s.cams[uid]
	// c.mqtt: it is a camera and it is ready, its state comes after its subscription
	wanted := host != "" && c != nil && c.mqtt != nil && !c.confCheck && s.devices[uid] == nil &&
		time.Since(c.openAt) > openRetry
	if wanted {
		c.openAt = time.Now()
	}
	s.mu.Unlock()
	if !wanted {
		return nil
	}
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
	return b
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
