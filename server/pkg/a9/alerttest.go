package a9

import (
	"net/http"
	"time"
)

// Only in the test build for #19. Firmware 202603171457 restarts about 33.5 s after each alert.
// The real answer to a9SendAlertV3 is not known. With ForwardAlert the camera gets what the real
// cloud answers. Without it, or when the cloud cannot be reached, each alert gets the next one of
// alertReplies. The log tells after which answers the camera restarted.

type alertReply struct {
	name   string
	status int
	data   any
	raw    []byte // from the real cloud: sent as it is, data is not used
}

var alertReplies = []alertReply{
	{name: "object", status: 200, data: Obj{}},
	{name: "string", status: 200, data: ""},
	{name: "404", status: 404},
	{name: "null", status: 200}, // what builds up to 19.2 answered
}

// alertRestartMax: a camera that asks getDevInfo this soon after an alert restarted because of it
const alertRestartMax = 45 * time.Second

func (s *Server) alertReplyFor(r *http.Request, body []byte, uid string) alertReply {
	reply := s.cloudAlertReply(r, body, uid)
	if reply == nil {
		next := s.nextAlertReply(uid)
		reply = &next
	}
	s.watchAlert(uid, reply.name)
	return *reply
}

func (s *Server) cloudAlertReply(r *http.Request, body []byte, uid string) *alertReply {
	if s.ForwardAlert == nil {
		return nil
	}
	status, res, err := s.ForwardAlert(r, body)
	if err != nil {
		s.Log.Warn().Err(err).Str("uid", uid).Msg("[a9] alert test: no answer from the real cloud")
		return nil
	}
	s.Log.Info().Str("uid", uid).Int("status", status).Str("response", string(res)).
		Msg("[a9] alert test: the real cloud answered")
	return &alertReply{name: "cloud", status: status, raw: res}
}

func (s *Server) nextAlertReply(uid string) alertReply {
	c := s.cam(uid)
	if c == nil {
		return alertReplies[0]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := alertReplies[c.alertN%len(alertReplies)]
	c.alertN++
	return r
}

// watchAlert logs "no restart" when the camera does not start again in time
func (s *Server) watchAlert(uid, reply string) {
	c := s.cam(uid)
	if c == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c.alertReply = reply
	at := c.alertAt
	time.AfterFunc(alertRestartMax, func() {
		s.mu.Lock()
		ok := c.alertAt.Equal(at) && c.alertReply != ""
		if ok {
			c.alertReply = ""
		}
		s.mu.Unlock()
		if ok {
			s.Log.Info().Str("uid", uid).Str("reply", reply).Msg("[a9] alert test: no restart")
		}
	})
}

// alertRestart is called when a camera starts
func (s *Server) alertRestart(uid string) {
	c := s.cam(uid)
	if c == nil {
		return
	}
	s.mu.Lock()
	reply, after := c.alertReply, time.Since(c.alertAt)
	c.alertReply = ""
	s.mu.Unlock()
	if reply != "" {
		s.Log.Info().Str("uid", uid).Str("reply", reply).Float64("seconds", after.Seconds()).
			Msg("[a9] alert test: camera restarted")
	}
}
