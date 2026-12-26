package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/cloud"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/diag"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/mqttspy"
)

// version is set at build time (-ldflags "-X main.version=...")
var version = "dev"

var (
	diags = diag.New()

	listenMu sync.Mutex
	listens  = map[string]string{} // name -> "addr" or "addr: error"
)

func setListen(name, addr string, err error) {
	listenMu.Lock()
	defer listenMu.Unlock()
	if err != nil {
		listens[name] = fmt.Sprintf("%s: %v", addr, err)
	} else {
		listens[name] = addr
	}
}

// serveMQTT is the MQTT broker for cameras with newer firmware (#18, #19). With forward, clients
// that are not cameras go to that broker. A busy port is not fatal: Mosquitto may use it.
// With upstream it relays to that real broker instead (#18).
func serveMQTT(addr, upstream, forward string, rewrite mqttspy.Rewrite) {
	if addr == "" {
		return
	}
	ln, err := net.Listen("tcp", addr)
	setListen("mqtt", addr, err)
	if err != nil {
		log.Warn().Err(err).Msg("[main] mqtt: port busy, cameras with newer firmware need it (see mqtt_forward in the docs)")
		return
	}
	go func() {
		trace := func(a string, rec map[string]any) { diags.Add("mqtt", a, rec) }
		if upstream != "" {
			log.Warn().Err(mqttspy.Relay(ln, upstream, cloud.Dial, rewrite, log, trace)).Msg("[main] mqtt")
			return
		}
		err := mqttspy.Serve(ln, log, trace, mqttspy.Options{
			Forward:   forward,
			IsCamera:  func(id, _ string) bool { return server.Known(id) },
			OnPublish: server.HandleMQTT,
			Reply: func(e mqttspy.Event) []mqttspy.Message {
				var out []mqttspy.Message
				for _, m := range server.ReplyMQTT(e.ClientID, e.Local, e.Topic, e.Payload) {
					out = append(out, mqttspy.Message(m))
				}
				return out
			},
		})
		log.Warn().Err(err).Msg("[main] mqtt")
	}()
}

// apiUnknown answers requests nothing else handles. A camera may call new paths.
func apiUnknown(w http.ResponseWriter, r *http.Request) {
	if host, _, _ := strings.Cut(r.Host, ":"); cloudHTTP != nil &&
		(strings.HasSuffix(host, "naxclow.com") || strings.HasSuffix(host, "naxclow.com.cn")) {
		cloudHTTP.ServeHTTP(w, r)
		return
	}
	diags.Add("http", r.RemoteAddr, map[string]any{
		"method": r.Method, "host": r.Host, "url": r.URL.RequestURI(), "headers": r.Header, "status": 404,
	})
	log.Debug().Str("addr", r.RemoteAddr).Str("host", r.Host).Msgf("[http] unknown %s %s", r.Method, r.URL.Path)
	http.NotFound(w, r)
}

// apiDiagnostics returns a JSON file to attach to a GitHub issue. Private data is hidden.
func apiDiagnostics(w http.ResponseWriter, _ *http.Request) {
	opts, _ := readAddonOptions()
	devices := []deviceJSON{}
	for _, d := range server.Devices() {
		devices = append(devices, toJSON(d))
	}
	events, logs := diags.Snapshot()
	hide := diag.NewLabels()
	for i, l := range logs {
		logs[i] = hide.RedactString(l)
	}
	listenMu.Lock()
	ls := map[string]string{}
	for k, v := range listens {
		ls[k] = v
	}
	listenMu.Unlock()

	out := map[string]any{
		"note":    "Private data is hidden (tokens, passwords, WiFi names, public IPs, parts of camera IDs and MACs). Please check before you post it.",
		"version": version,
		"time":    time.Now().Format(time.RFC3339),
		"options": opts,
		"listen":  ls,
		"devices": hide.Redact(devices),
		"events":  hide.Redact(events),
		"log":     logs,
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="a9-cam-diagnostics-%s.json"`, time.Now().Format("20060102-150405")))
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}
