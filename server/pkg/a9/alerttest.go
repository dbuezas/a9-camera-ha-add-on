package a9

import "time"

// Only in the test build for #19. Firmware 202603171457 restarts about 33.5 s after each alert.
// The real answer to a9SendAlertV3 is not known, so each alert gets the next one of these, and
// the log tells after which ones the camera restarted.

type alertReply struct {
	name   string
	status int
	data   any
}

var alertReplies = []alertReply{
	{"object", 200, Obj{}},
	{"string", 200, ""},
	{"404", 404, nil},
	{"null", 200, nil}, // what builds up to 19.2 answered
}

// alertRestartMax: a camera that asks getDevInfo this soon after an alert restarted because of it
const alertRestartMax = 45 * time.Second

func (s *Server) nextAlertReply(uid string) alertReply {
	c := s.cam(uid)
	if c == nil {
		return alertReplies[0]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := alertReplies[c.alertN%len(alertReplies)]
	c.alertN++
	c.alertReply = r.name
	at := c.alertAt
	time.AfterFunc(alertRestartMax, func() {
		s.mu.Lock()
		ok := c.alertAt.Equal(at) && c.alertReply != ""
		if ok {
			c.alertReply = ""
		}
		s.mu.Unlock()
		if ok {
			s.Log.Info().Str("uid", uid).Str("reply", r.name).Msg("[a9] alert test: no restart")
		}
	})
	return r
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
