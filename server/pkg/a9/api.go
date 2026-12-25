package a9

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// APIPrefix is the path of the fake cloud API. The camera calls it on port 80.
const APIPrefix = "/app/api/"

// HandleAPI answers the bootstrap requests of the camera (POST /app/api/...)
func (s *Server) HandleAPI(w http.ResponseWriter, r *http.Request) {
	var data any
	status := 200
	var raw []byte // the whole answer, when it comes from the real cloud
	reqBody, _ := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	s.cam(r.URL.Query().Get("devicesCode"))

	switch strings.TrimPrefix(r.URL.Path, APIPrefix) {
	case "ApiSysDevicesBatch/registerDevices":
		// first boot only: the cloud gives the camera its UID
		data = fmt.Sprintf("0800c00%05d", rand.IntN(100000))

	case "ApiSysDevicesBatch/confirm", "ApiSysDevices/a9bindingAppDevice":

	case "ApiSysDevices/getDevInfo":
		// newer firmware (2024+) asks this first, then calls getA9ConfCheck.
		// userInfo_state is required (intx82/a9-v720#51), null ota fields mean no update.
		// The other fields and their order are those of the real cloud (same issue): firmware
		// 202509111709 (#18) asks again and again with only the required ones.
		uid := r.URL.Query().Get("devicesCode")
		now := time.Now()
		_, offset := now.Zone()
		data = Obj{
			{"userInfo_userId", "10000001"},
			{"ota_url", nil},
			{"ota_version", nil},
			{"ntpTimer", now.Unix()},
			{"userInfo_state", 1},
			{"timeZone", offset / 3600},
			{"cloudStorage", 0},
		}
		s.Log.Info().Str("uid", uid).Str("addr", r.RemoteAddr).Msg("[a9] dev info")
		s.alertRestart(uid)
		if n := s.countDevInfo(uid); n == devInfoRepeats {
			s.Log.Warn().Str("uid", uid).Int("times", n).
				Msg("[a9] camera asks getDevInfo again and again and never asks getA9ConfCheck: it does not accept the answer")
		}

	case "ApiServer/getA9ConfCheck":
		// tells the camera where its TCP server is
		uid := r.URL.Query().Get("devicesCode")
		s.resetDevInfo(uid)
		data = Obj{
			{"tcpPort", s.TCPPort},
			{"uid", uid},
			{"isBind", "8"},
			{"domain", "v720.naxclow.com"},
			{"updateUrl", nil},
			{"host", s.hostFor(r)},
			{"currTime", strconv.FormatInt(time.Now().Unix(), 10)},
			{"pwd", "deadbeef"},
			{"version", nil},
		}
		s.Log.Info().Str("uid", uid).Str("addr", r.RemoteAddr).Str("path", r.URL.Path).Msg("[a9] bootstrap")

	case "ApiAlertRecord/a9SendAlertV3":
		// firmware 2026 (#19) reports alerts, probably motion. The answer is a guess.
		uid := s.alert(r, reqBody)
		reply := s.alertReplyFor(r, reqBody, uid)
		data, status, raw = reply.data, reply.status, reply.raw
		s.Log.Info().Str("uid", uid).Str("addr", r.RemoteAddr).
			Str("query", r.URL.RawQuery).Str("body", string(reqBody)).Str("reply", reply.name).Msg("[a9] alert")

	default:
		s.Log.Warn().Str("path", r.URL.Path).Msg("[a9] unknown api request")
		s.traceHTTP(r, reqBody, 404, nil)
		http.NotFound(w, r)
		return
	}

	if raw == nil && status != 200 {
		s.traceHTTP(r, reqBody, status, nil)
		http.Error(w, http.StatusText(status), status)
		return
	}

	body, _ := json.Marshal(Obj{{"code", 200}, {"message", "OK"}, {"data", data}})
	if raw != nil {
		body = raw
	}
	s.traceHTTP(r, reqBody, status, body)

	// The real server is nginx in front of Java and answers "HTTP/1.1 200 " without "OK".
	// Write the same bytes, the camera firmware is the only client.
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	defer conn.Close()
	_, _ = fmt.Fprintf(rw, "HTTP/1.1 %d \r\n"+
		"Server: nginx/1.14.0 (Ubuntu)\r\n"+
		"Date: %s\r\n"+
		"Content-Type: application/json\r\n"+
		"Content-Length: %d\r\n"+
		"Connection: close\r\n\r\n%s",
		status, time.Now().UTC().Format(http.TimeFormat), len(body), body)
	_ = rw.Flush()
}

func (s *Server) hostFor(r *http.Request) string {
	if s.Host != "" {
		return s.Host
	}
	if addr, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok {
		return addr.IP.String()
	}
	return ""
}

// a camera that asks getDevInfo this often without getA9ConfCheck does not accept the answer
const devInfoRepeats = 3

func (s *Server) countDevInfo(uid string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.devInfo == nil {
		s.devInfo = map[string]int{}
	}
	s.devInfo[uid]++
	return s.devInfo[uid]
}

func (s *Server) resetDevInfo(uid string) {
	s.mu.Lock()
	delete(s.devInfo, uid)
	s.mu.Unlock()
}

// traceHTTP gives a camera request and its answer to OnTrace
func (s *Server) traceHTTP(r *http.Request, reqBody []byte, status int, resBody []byte) {
	if s.OnTrace == nil {
		return
	}
	s.OnTrace("http", r.RemoteAddr, map[string]any{
		"method":   r.Method,
		"host":     r.Host,
		"url":      r.URL.RequestURI(),
		"headers":  r.Header,
		"body":     string(reqBody),
		"status":   status,
		"response": string(resBody),
	})
}
