// a9-cam is a fake cloud server for A9 / V720 mini cameras.
// It serves the cameras as MJPEG, JPEG snapshot and RTSP (MJPEG + PCMA audio).
package main

import (
	"embed"
	"encoding/json"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the add-on image has no time zone files, HA passes TZ

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/magic"
	"github.com/AlexxIT/go2rtc/pkg/mjpeg"
	"github.com/AlexxIT/go2rtc/pkg/rtsp"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/cloud"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/diag"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/hub"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/mqttspy"
	"github.com/dbuezas/a9-camera-ha-add-on/server/pkg/a9"
	"github.com/rs/zerolog"
)

//go:embed web
var web embed.FS

var (
	log     zerolog.Logger
	server  *a9.Server
	streams *hub.Hub

	cloudHTTP *cloud.HTTP // relay mode (#18): camera API requests go to the real cloud
)

func main() {
	httpAddr := flag.String("http", ":80", "camera cloud API address, the cameras call port 80 (empty: off)")
	uiAddr := flag.String("ui", ":8557", "web UI and integration API address")
	settingsPath := flag.String("settings", "", "JSON file for per camera settings (default: /data/settings.json in the add-on)")
	camPort := flag.Int("port", 6123, "camera TCP and UDP port")
	rtspAddr := flag.String("rtsp", ":8556", "RTSP address, empty to disable")
	host := flag.String("host", "", "IP announced to the cameras (default: the IP they connected to)")
	mqttAddr := flag.String("mqtt", "", "MQTT broker address, ex: :1883, cameras with newer firmware need it (empty: off)")
	relay := flag.Bool("relay", false, "pass the cameras on to the real Naxclow cloud and record both sides, no local video (#18)")
	mqttUpstream := flag.String("mqtt-upstream", "v720.p2p.naxclow.com:1883", "real MQTT broker for -relay")
	mqttForward := flag.String("mqtt-forward", "", "broker for MQTT clients that are not cameras, ex: 127.0.0.1:1885 (#19)")
	level := flag.String("log", "", "log level: trace, debug, info, warn, error (default: add-on option or info)")
	flag.Parse()

	opts, isAddon := readAddonOptions()
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if *level == "" {
		*level = opts.LogLevel
	}
	if isAddon {
		if !set["http"] && opts.CameraHTTPPort != nil {
			*httpAddr = ""
			if *opts.CameraHTTPPort > 0 {
				*httpAddr = ":" + strconv.Itoa(*opts.CameraHTTPPort)
			}
		}
		// off by default: after a host restart it could take the port before Mosquitto does
		if !set["mqtt"] && (opts.MQTTBroker || opts.MQTTForward != "") {
			*mqttAddr = ":1883"
		}
		if !set["mqtt-forward"] && opts.MQTTForward != "" {
			*mqttForward = opts.MQTTForward
		}
		if !set["relay"] {
			*relay = opts.CloudRelay
		}
		if !set["mqtt-upstream"] && opts.MQTTUpstream != "" {
			*mqttUpstream = opts.MQTTUpstream
		}
		if *settingsPath == "" {
			*settingsPath = "/data/settings.json"
		}
	}
	if *relay && *mqttAddr == "" {
		*mqttAddr = ":1883"
	}
	lvl, err := zerolog.ParseLevel(*level)
	if err != nil || *level == "" {
		lvl = zerolog.InfoLevel
	}
	zerolog.TimeFieldFormat = time.RFC3339Nano // the console writer shows milliseconds
	// stdout gets the chosen level, the diagnostics file always gets debug
	console := zerolog.ConsoleWriter{Out: diag.Writer{W: os.Stdout}, TimeFormat: "15:04:05.000"}
	diagWriter := zerolog.ConsoleWriter{Out: diags, TimeFormat: "15:04:05.000", NoColor: true}
	log = zerolog.New(zerolog.MultiLevelWriter(
		&zerolog.FilteredLevelWriter{Writer: zerolog.LevelWriterAdapter{Writer: console}, Level: lvl},
		&zerolog.FilteredLevelWriter{Writer: zerolog.LevelWriterAdapter{Writer: diagWriter}, Level: zerolog.DebugLevel},
	)).Level(min(lvl, zerolog.DebugLevel)).With().Timestamp().Logger()
	log.Info().Str("version", version).Msg("[main] start")

	server = a9.NewServer()
	server.Log = log
	server.TCPPort = *camPort
	server.Host = *host
	server.OnUpdate = bus.publish
	server.OnTrace = func(kind, addr string, data map[string]any) { diags.Add(kind, addr, data) }
	server.SettingsPath = *settingsPath
	server.LoadSettings()

	streams = hub.New(func(name string) (core.Producer, error) {
		return server.Dial("a9:" + name)
	})

	upstream := ""
	var rewriteMQTT mqttspy.Rewrite
	serveTCP, serveUDP := server.ServeTCP, server.ServeUDP
	if *relay {
		upstream = *mqttUpstream
		trace := func(kind, addr string, data map[string]any) { diags.Add(kind, addr, data) }
		data := &cloud.Data{Dial: cloud.Dial, Log: log, Trace: trace, Host: *host, Port: *camPort}
		cloudHTTP = &cloud.HTTP{Dial: cloud.Dial, Log: log, Trace: trace, Rewrite: data.RewriteHTTP}
		rewriteMQTT = data.Rewrite
		serveTCP, serveUDP = data.ServeTCP, data.ServeUDP
		log.Warn().Str("mqtt_upstream", upstream).
			Msg("[main] relay mode: cameras talk to the real Naxclow cloud through this server, no local video")
	}

	camAddr := ":" + strconv.Itoa(*camPort)

	tcp, err := net.Listen("tcp", camAddr)
	setListen("camera", camAddr, err)
	if err != nil {
		log.Fatal().Err(err).Msg("[main] camera tcp")
	}
	go func() { log.Fatal().Err(serveTCP(tcp)).Msg("[main] camera tcp") }()

	udpAddr, _ := net.ResolveUDPAddr("udp", camAddr)
	udp, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		log.Fatal().Err(err).Msg("[main] camera udp")
	}
	go func() { log.Fatal().Err(serveUDP(udp)).Msg("[main] camera udp") }()

	if *rtspAddr != "" {
		ln, err := net.Listen("tcp", *rtspAddr)
		if err != nil {
			log.Fatal().Err(err).Msg("[main] rtsp")
		}
		go serveRTSP(ln)
	}

	serveMQTT(*mqttAddr, upstream, *mqttForward, rewriteMQTT)

	mux := routes()

	// Port 80 serves everything too, so old links keep working
	if *httpAddr != "" {
		ln, err := net.Listen("tcp", *httpAddr)
		setListen("camera_http", *httpAddr, err)
		if err != nil {
			log.Fatal().Err(err).Msg("[main] camera http (port 80 used by another add-on? see the camera_http_port option)")
		}
		go func() { log.Fatal().Err(http.Serve(ln, mux)).Msg("[main] camera http") }()
	}

	ln, err := net.Listen("tcp", *uiAddr)
	setListen("ui", *uiAddr, err)
	if err != nil {
		log.Fatal().Err(err).Msg("[main] ui")
	}
	log.Info().Str("camera_http", *httpAddr).Str("ui", *uiAddr).Int("camera", *camPort).Str("rtsp", *rtspAddr).
		Str("mqtt", *mqttAddr).Msg("[main] listen")
	go discover(ln.Addr().(*net.TCPAddr).Port)
	log.Fatal().Err(http.Serve(ln, mux)).Msg("[main] ui")
}

func routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+a9.APIPrefix, func(w http.ResponseWriter, r *http.Request) {
		if cloudHTTP != nil {
			cloudHTTP.ServeHTTP(w, r)
			return
		}
		server.HandleAPI(w, r)
	})
	mux.HandleFunc("GET /dev/list", apiList)
	mux.HandleFunc("GET /dev/{uid}/live", apiMJPEG)
	mux.HandleFunc("GET /dev/{uid}/snapshot", apiSnapshot)
	mux.HandleFunc("GET /dev/{uid}/cmd", apiCommand)
	mux.HandleFunc("GET /api/devices", apiDevices)
	mux.HandleFunc("GET /api/events", apiEvents)
	mux.HandleFunc("POST /api/devices/{uid}/command", apiCommandJSON)
	mux.HandleFunc("POST /api/devices/{uid}/refresh", apiRefresh)
	mux.HandleFunc("POST /api/devices/{uid}/settings", apiSettings)
	mux.HandleFunc("GET /api/diagnostics", apiDiagnostics)
	mux.HandleFunc("/", apiUnknown)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, web, "web/index.html")
	})
	return mux
}

func apiList(w http.ResponseWriter, _ *http.Request) {
	type item struct {
		UID       string         `json:"uid"`
		Host      string         `json:"host"`
		Port      int            `json:"port"`
		Streaming bool           `json:"streaming"`
		Since     time.Time      `json:"connected_at"`
		Info      map[string]any `json:"info,omitempty"`
	}
	items := []item{}
	for _, d := range server.Devices() {
		host, port, _ := net.SplitHostPort(d.RemoteAddr())
		p, _ := strconv.Atoi(port)
		items = append(items, item{
			UID: d.UID, Host: host, Port: p, Streaming: d.Streaming(), Since: d.ConnectedAt, Info: d.Info(),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(items)
}

func apiMJPEG(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	cons := mjpeg.NewConsumer()
	cons.WithRequest(r)

	stream := streams.Get(uid)
	if err := stream.AddConsumer(cons); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer stream.RemoveConsumer(cons)

	log.Debug().Str("uid", uid).Str("addr", r.RemoteAddr).Msg("[http] mjpeg start")

	h := w.Header()
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "close")
	h.Set("Pragma", "no-cache")

	mw := mjpeg.NewWriter(w)
	// ?raw: same body, but HA ingress compresses multipart and drops its boundary,
	// so the web UI reads this type and splits the frames itself
	if r.URL.Query().Has("raw") {
		h.Set("Content-Type", "application/octet-stream")
	}
	_, _ = cons.WriteTo(mw)

	log.Debug().Str("uid", uid).Str("addr", r.RemoteAddr).Msg("[http] mjpeg stop")
}

// apiSnapshot returns a fresh frame. With ?max_age=SECONDS a recent frame is returned
// without waking the camera, which saves battery.
func apiSnapshot(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if maxAge, err := strconv.Atoi(r.URL.Query().Get("max_age")); err == nil {
		if dev := server.Get(uid); dev != nil {
			if b, at := dev.LastFrame(); b != nil && time.Since(at) <= time.Duration(maxAge)*time.Second {
				writeJPEG(w, b)
				return
			}
		}
	}

	cons := magic.NewKeyframe()
	cons.WithRequest(r)

	stream := streams.Get(uid)
	if err := stream.AddConsumer(cons); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	// the first frame takes about 1 second, the camera needs a new data channel
	timer := time.AfterFunc(15*time.Second, func() { _ = cons.Stop() })
	once := &core.OnceBuffer{}
	_, _ = cons.WriteTo(once)
	timer.Stop()
	stream.RemoveConsumer(cons)

	b := once.Buffer()
	if len(b) == 0 {
		http.Error(w, "timeout", http.StatusGatewayTimeout)
		return
	}
	writeJPEG(w, mjpeg.FixJPEG(b))
}

func writeJPEG(w http.ResponseWriter, b []byte) {
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("Content-Length", strconv.Itoa(len(b)))
	h.Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}

// apiCommand forwards the query to the camera, in the same order, ex: ?code=202&IrLed=1
func apiCommand(w http.ResponseWriter, r *http.Request) {
	dev := server.Get(r.PathValue("uid"))
	if dev == nil {
		http.Error(w, a9.ErrNotConnected.Error(), http.StatusServiceUnavailable)
		return
	}

	var cmd a9.Obj
	for _, pair := range strings.Split(r.URL.RawQuery, "&") {
		k, v, _ := strings.Cut(pair, "=")
		if k == "" {
			continue
		}
		var value any = v
		if i, err := strconv.Atoi(v); err == nil {
			value = i
		}
		cmd = append(cmd, a9.KV{Key: k, Value: value})
	}
	if len(cmd) == 0 {
		http.Error(w, "empty command", http.StatusBadRequest)
		return
	}

	dev.SendCommand(cmd)
	log.Info().Str("uid", dev.UID).Msgf("[http] command %s", r.URL.RawQuery)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cmd)
}

func serveRTSP(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleRTSP(rtsp.NewServer(conn))
	}
}

func handleRTSP(conn *rtsp.Conn) {
	var stream *hub.Stream

	conn.Listen(func(msg any) {
		if msg != rtsp.MethodDescribe || len(conn.URL.Path) < 2 {
			return
		}
		name := conn.URL.Path[1:]
		conn.SessionName = "a9-cam"
		conn.Medias = []*core.Media{
			{Kind: core.KindVideo, Direction: core.DirectionSendonly, Codecs: []*core.Codec{{Name: core.CodecJPEG}}},
			{Kind: core.KindAudio, Direction: core.DirectionSendonly, Codecs: []*core.Codec{{Name: core.CodecPCMA}}},
		}
		s := streams.Get(name)
		if err := s.AddConsumer(conn); err != nil {
			log.Debug().Err(err).Str("uid", name).Msg("[rtsp]")
			return
		}
		stream = s
		log.Debug().Str("uid", name).Str("addr", conn.Connection.RemoteAddr).Msg("[rtsp] start")
	})

	if err := conn.Accept(); err != nil {
		if err != io.EOF {
			log.Debug().Err(err).Msg("[rtsp] accept")
		}
	} else if stream != nil {
		_ = conn.Handle()
	}

	if stream != nil {
		stream.RemoveConsumer(conn)
		log.Debug().Str("addr", conn.Connection.RemoteAddr).Msg("[rtsp] stop")
	}
	_ = conn.Close()
}
