package a9

import (
	"cmp"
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

// ReplyMQTT is what the real cloud sends when a camera says it is online (#18): the time
func (s *Server) ReplyMQTT(topic string, payload []byte) (string, []byte) {
	var msg struct {
		Device string `json:"device"`
		Status int    `json:"status"`
	}
	if topic != mqttStatusTopic || json.Unmarshal(payload, &msg) != nil || msg.Device == "" || msg.Status != 1 {
		return "", nil
	}
	now := time.Now()
	_, offset := now.Zone()
	b, _ := json.Marshal(Obj{{"code", 216}, {"ntpTimer", now.Unix()}, {"timeZone", offset / 3600}})
	return mqttSubTopic + msg.Device, b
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
