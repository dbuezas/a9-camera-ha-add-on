package a9_test

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/fakecam"
	"github.com/dbuezas/a9-camera-ha-add-on/server/pkg/a9"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

// startServer listens on a free port, TCP and UDP on the same number like the real setup
func startServer(t *testing.T) (*a9.Server, string) {
	t.Helper()
	for range 20 {
		tcp, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := tcp.Addr().(*net.TCPAddr)
		udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: addr.IP, Port: addr.Port})
		if err != nil {
			_ = tcp.Close()
			continue
		}
		srv := a9.NewServer()
		srv.TCPPort = addr.Port
		go srv.ServeTCP(tcp)
		go srv.ServeUDP(udp)
		t.Cleanup(func() { _ = tcp.Close(); _ = udp.Close() })
		return srv, addr.String()
	}
	t.Fatal("no free port")
	return nil, ""
}

func waitDevice(t *testing.T, srv *a9.Server, uid string) *a9.Device {
	t.Helper()
	var dev *a9.Device
	require.Eventually(t, func() bool { dev = srv.Get(uid); return dev != nil }, 2*time.Second, 10*time.Millisecond)
	return dev
}

func TestStream(t *testing.T) {
	srv, addr := startServer(t)
	cam, err := fakecam.Dial(addr, "0800c0035826")
	require.NoError(t, err)
	defer cam.Close()

	dev := waitDevice(t, srv, "0800c0035826")
	require.False(t, dev.Streaming())

	video := make(chan []byte, 100)
	audio := make(chan []byte, 100)
	sub := &a9.Subscriber{
		OnVideo: func(b []byte) { video <- b },
		OnAudio: func(b []byte) { audio <- b },
	}
	dev.Subscribe(sub)
	require.True(t, dev.Streaming())

	for i := range 6 {
		select {
		case f := <-video:
			require.Equal(t, cam.Frames[i%2], f)
		case <-time.After(3 * time.Second):
			t.Fatal("no video")
		}
	}
	require.Len(t, <-audio, 800)

	// the camera must get acks for the packets it sent
	require.Eventually(t, func() bool { return cam.AckedPIDs.Load() > 20 }, time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, cam.NATs.Load())
	require.EqualValues(t, 1, cam.Opens.Load())

	// base info is kept
	require.Equal(t, "202302031142", dev.Info()["version"])

	dev.Unsubscribe(sub)
	require.Eventually(t, func() bool { return cam.Closes.Load() == 1 }, time.Second, 10*time.Millisecond)
	require.False(t, dev.Streaming())

	// a new subscriber opens a new data channel, like the real camera wants
	video2 := make(chan []byte, 100)
	sub2 := &a9.Subscriber{OnVideo: func(b []byte) { video2 <- b }}
	dev.Subscribe(sub2)
	select {
	case <-video2:
	case <-time.After(3 * time.Second):
		t.Fatal("no video after restart")
	}
	require.EqualValues(t, 2, cam.NATs.Load())
	dev.Unsubscribe(sub2)
}

func TestTwoCameras(t *testing.T) {
	srv, addr := startServer(t)
	cams := map[string]*fakecam.Cam{}
	for i, uid := range []string{"0800c0035826", "0800c0035072"} {
		cam, err := fakecam.Dial(addr, uid)
		require.NoError(t, err)
		cam.Frames = [][]byte{fakecam.FakeJPEG(byte(10 + i))}
		defer cam.Close()
		cams[uid] = cam
	}
	require.Eventually(t, func() bool { return len(srv.Devices()) == 2 }, 2*time.Second, 10*time.Millisecond)

	// Both cameras are on 127.0.0.1 here, so the data channel can only be matched by
	// IP for one camera at a time. On a real network each camera has its own IP.
	for uid, cam := range cams {
		dev := srv.Get(uid)
		got := make(chan []byte, 10)
		sub := &a9.Subscriber{OnVideo: func(b []byte) { got <- b }}
		dev.Subscribe(sub)
		select {
		case f := <-got:
			require.Equal(t, cam.Frames[0], f, uid)
		case <-time.After(3 * time.Second):
			t.Fatal("no video from", uid)
		}
		dev.Unsubscribe(sub)
		require.Eventually(t, func() bool { return cam.Closes.Load() == 1 }, time.Second, 10*time.Millisecond)
	}
}

// When fragments are lost the frames are dropped, then the watchdog opens a new data channel
func TestWatchdog(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	srv, addr := startServer(t)
	cam, err := fakecam.Dial(addr, "0800c0035826")
	require.NoError(t, err)
	defer cam.Close()
	cam.DropFragment = 1 // every frame broken

	dev := waitDevice(t, srv, "0800c0035826")
	sub := &a9.Subscriber{OnVideo: func([]byte) {}}
	dev.Subscribe(sub)
	defer dev.Unsubscribe(sub)

	require.Eventually(t, func() bool { return cam.NATs.Load() >= 2 }, 8*time.Second, 50*time.Millisecond)
}

func TestNATBusy(t *testing.T) {
	srv, addr := startServer(t)
	cam, err := fakecam.Dial(addr, "0800c0035826")
	require.NoError(t, err)
	defer cam.Close()
	cam.NATBusy.Store(2)

	dev := waitDevice(t, srv, "0800c0035826")
	video := make(chan []byte, 100)
	sub := &a9.Subscriber{OnVideo: func(b []byte) { video <- b }}
	dev.Subscribe(sub)
	defer dev.Unsubscribe(sub)

	// two retries after 1 s each, well before the 5 s watchdog
	select {
	case <-video:
	case <-time.After(4 * time.Second):
		t.Fatal("no video")
	}
	require.EqualValues(t, 3, cam.NATs.Load())
}

func TestReconnect(t *testing.T) {
	srv, addr := startServer(t)
	cam, err := fakecam.Dial(addr, "0800c0035826")
	require.NoError(t, err)
	dev := waitDevice(t, srv, "0800c0035826")

	// same camera connects again (ex: after a WiFi drop), the old connection is dropped
	cam2, err := fakecam.Dial(addr, "0800c0035826")
	require.NoError(t, err)
	defer cam2.Close()

	select {
	case <-dev.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("old device not closed")
	}
	require.Eventually(t, func() bool { d := srv.Get("0800c0035826"); return d != nil && d != dev }, time.Second, 10*time.Millisecond)

	cam.Close()
	time.Sleep(50 * time.Millisecond)
	require.NotNil(t, srv.Get("0800c0035826"), "closing the old connection must not remove the new one")

	cam2.Close()
	require.Eventually(t, func() bool { return srv.Get("0800c0035826") == nil }, 2*time.Second, 10*time.Millisecond)
}

func TestCommand(t *testing.T) {
	srv, addr := startServer(t)
	cam, err := fakecam.Dial(addr, "0800c0035826")
	require.NoError(t, err)
	defer cam.Close()

	dev := waitDevice(t, srv, "0800c0035826")
	dev.SendCommand(a9.Obj{{Key: "code", Value: 202}, {Key: "IrLed", Value: 1}})

	select {
	case c := <-cam.Commands:
		require.EqualValues(t, 202, c["code"])
		require.EqualValues(t, 1, c["IrLed"])
	case <-time.After(2 * time.Second):
		t.Fatal("no command")
	}
}

func TestRegistrationGarbage(t *testing.T) {
	srv, addr := startServer(t)
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	_, _ = conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = io.ReadAll(conn)
	// closed by the server: EOF or reset, but not a timeout
	var ne net.Error
	require.False(t, errors.As(err, &ne) && ne.Timeout(), err)
	require.Empty(t, srv.Devices())
}

func TestAPI(t *testing.T) {
	srv := a9.NewServer()
	ts := httptest.NewServer(http.HandlerFunc(srv.HandleAPI))
	defer ts.Close()

	res, err := http.Post(ts.URL+"/app/api/ApiServer/getA9ConfCheck?devicesCode=0800c0035826&random=BCDEFG&token=dc4501c89a", "", nil)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	require.Equal(t, "application/json", res.Header.Get("Content-Type"))

	var body struct {
		Code int `json:"code"`
		Data struct {
			TCPPort int    `json:"tcpPort"`
			UID     string `json:"uid"`
			Host    string `json:"host"`
		} `json:"data"`
	}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&body))
	require.Equal(t, 200, body.Code)
	require.Equal(t, 6123, body.Data.TCPPort)
	require.Equal(t, "0800c0035826", body.Data.UID)
	require.Equal(t, "127.0.0.1", body.Data.Host) // the IP the camera connected to

	res2, err := http.Post(ts.URL+"/app/api/ApiSysDevicesBatch/registerDevices?batch=A9_X4_V12", "", nil)
	require.NoError(t, err)
	b, _ := io.ReadAll(res2.Body)
	res2.Body.Close()
	require.True(t, strings.Contains(string(b), `"data":"0800c00`), string(b))

	res3, err := http.Post(ts.URL+"/app/api/Unknown", "", nil)
	require.NoError(t, err)
	res3.Body.Close()
	require.Equal(t, 404, res3.StatusCode)
}

func TestAudioOff(t *testing.T) {
	srv, addr := startServer(t)
	srv.SettingsPath = t.TempDir() + "/settings.json"
	srv.LoadSettings()

	cam, err := fakecam.Dial(addr, "0800c0035826")
	require.NoError(t, err)
	defer cam.Close()
	dev := waitDevice(t, srv, "0800c0035826")
	require.True(t, dev.Settings().Audio)

	require.NoError(t, dev.SetAudio(false))
	video := make(chan []byte, 100)
	audio := make(chan []byte, 100)
	sub := &a9.Subscriber{OnVideo: func(b []byte) { video <- b }, OnAudio: func(b []byte) { audio <- b }}
	dev.Subscribe(sub)
	for range 5 {
		select {
		case <-video:
		case <-time.After(3 * time.Second):
			t.Fatal("no video")
		}
	}
	// the stream starts with audio (the camera wants that), then switches to video only:
	// the camera stops sending audio and nothing reaches the subscriber
	require.Empty(t, audio)
	sent := cam.AudioSent.Load()
	time.Sleep(500 * time.Millisecond)
	require.Equal(t, sent, cam.AudioSent.Load(), "the camera still sends audio")
	require.LessOrEqual(t, sent, int32(2))

	// turning audio on while streaming reopens the stream with audio
	require.NoError(t, dev.SetAudio(true))
	select {
	case <-audio:
	case <-time.After(3 * time.Second):
		t.Fatal("no audio after turning it on")
	}
	dev.Unsubscribe(sub)

	// the setting is saved and loaded again by a new server
	require.NoError(t, dev.SetAudio(false))
	b, err := os.ReadFile(srv.SettingsPath)
	require.NoError(t, err)
	require.JSONEq(t, `{"0800c0035826":{"audio":false}}`, string(b))

	srv2, addr2 := startServer(t)
	srv2.SettingsPath = srv.SettingsPath
	srv2.LoadSettings()
	cam2, err := fakecam.Dial(addr2, "0800c0035826")
	require.NoError(t, err)
	defer cam2.Close()
	require.False(t, waitDevice(t, srv2, "0800c0035826").Settings().Audio)
}

func TestAPIGetDevInfo(t *testing.T) {
	srv := a9.NewServer()
	ts := httptest.NewServer(http.HandlerFunc(srv.HandleAPI))
	defer ts.Close()
	res, err := http.Post(ts.URL+"/app/api/ApiSysDevices/getDevInfo?devicesCode=5c0015012C00&random=XKVJWJ&token=7b934e6b39", "", nil)
	require.NoError(t, err)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	require.Equal(t, 200, res.StatusCode)

	// ntpTimer is the time now, the rest is fixed. The key order is that of the real cloud.
	var body struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(b, &body))
	require.InDelta(t, float64(time.Now().Unix()), body.Data["ntpTimer"], 5)
	b = regexp.MustCompile(`"ntpTimer":\d+,"userInfo_state":1,"timeZone":-?\d+`).ReplaceAll(b, []byte(`"ntpTimer":0,"userInfo_state":1,"timeZone":0`))
	require.Equal(t, `{"code":200,"message":"OK","data":{"userInfo_userId":"10000001","ota_url":null,"ota_version":null,"ntpTimer":0,"userInfo_state":1,"timeZone":0,"cloudStorage":0}}`, string(b))
}

func TestAPITrace(t *testing.T) {
	srv := a9.NewServer()
	var traces []map[string]any
	srv.OnTrace = func(kind, addr string, data map[string]any) {
		require.Equal(t, "http", kind)
		traces = append(traces, data)
	}
	ts := httptest.NewServer(http.HandlerFunc(srv.HandleAPI))
	defer ts.Close()
	res, err := http.Post(ts.URL+"/app/api/ApiSysDevices/newThing?devicesCode=0800c0000001", "text/plain", strings.NewReader("hello"))
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 404, res.StatusCode)
	require.Len(t, traces, 1)
	require.Equal(t, "/app/api/ApiSysDevices/newThing?devicesCode=0800c0000001", traces[0]["url"])
	require.Equal(t, "hello", traces[0]["body"])
}

// Firmware 202603171457 (#19) sends alerts. They get an OK, and the UID becomes known.
func TestAPIAlert(t *testing.T) {
	srv := a9.NewServer()
	ts := httptest.NewServer(http.HandlerFunc(srv.HandleAPI))
	defer ts.Close()
	require.False(t, srv.Known("080c0e0847F1"))
	res, err := http.Post(ts.URL+"/app/api/ApiAlertRecord/a9SendAlertV3?devicesCode=080c0e0847F1", "", nil)
	require.NoError(t, err)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	require.Equal(t, `{"code":200,"message":"OK","data":null}`, string(b))
	require.True(t, srv.Known("080c0e0847F1"))
}

// Newer firmware publishes its state by MQTT (#19). It joins the TCP base info, newest wins,
// and its secrets are dropped.
func TestMQTTInfo(t *testing.T) {
	srv, addr := startServer(t)
	cam, err := fakecam.Dial(addr, "0800c0035826")
	require.NoError(t, err)
	defer cam.Close()
	dev := waitDevice(t, srv, "0800c0035826")
	require.Eventually(t, func() bool { return dev.Info()["version"] != nil }, 2*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 100, dev.Info()["devPower"])

	srv.HandleMQTT(a9.MQTTEvent{Topic: a9.MQTTInfoTopic, Payload: []byte(`{"devPower":55,"pirGrade":2,"devicesCode":"0800c0035826","token":"abc","random":"XYZ"}`)})
	info := dev.Info()
	require.EqualValues(t, 55, info["devPower"])
	require.EqualValues(t, 2, info["pirGrade"])
	require.Equal(t, "202302031142", info["version"])
	require.NotContains(t, info, "token")
	require.NotContains(t, info, "random")
	require.NotContains(t, info, "devicesCode")

	srv.HandleMQTT(a9.MQTTEvent{Topic: "Naxclow/P2P/Users/Device/Status", Payload: []byte(`{"devicesCode":"0800c0035826","devPower":1}`)})
	require.EqualValues(t, 55, dev.Info()["devPower"], "other topics are ignored")
}

// Firmware 202603171457 sends the UID in a form body (#19)
func TestAlertFormBody(t *testing.T) {
	srv := a9.NewServer()
	ts := httptest.NewServer(http.HandlerFunc(srv.HandleAPI))
	defer ts.Close()
	res, err := http.Post(ts.URL+"/app/api/ApiAlertRecord/a9SendAlertV3", "application/x-www-form-urlencoded",
		strings.NewReader("devicesCode=080c0e0847F1&random=ABCDEF&token=0123456789"))
	require.NoError(t, err)
	res.Body.Close()
	require.True(t, srv.Known("080c0e0847F1"))
}

// An alert without a UID belongs to the connected camera with that IP
func TestAlertByIP(t *testing.T) {
	srv, addr := startServer(t)
	cam, err := fakecam.Dial(addr, "0800c0035826")
	require.NoError(t, err)
	defer cam.Close()
	dev := waitDevice(t, srv, "0800c0035826")
	require.True(t, dev.LastAlert().IsZero())

	ts := httptest.NewServer(http.HandlerFunc(srv.HandleAPI))
	defer ts.Close()
	res, err := http.Post(ts.URL+"/app/api/ApiAlertRecord/a9SendAlertV3", "application/json", strings.NewReader(`{"type":1}`))
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	require.WithinDuration(t, time.Now(), dev.LastAlert(), 2*time.Second)
}

const (
	mqttUID    = "5c000e001D88"
	statusT    = "Naxclow/P2P/Users/Device/Status"
	infoT      = "Naxclow/P2P/Users/Device/Info"
	mqttOnline = `{"device":"5c000e001D88","token":"x","status": 1}`
	mqttState  = `{"devicesCode":"5c000e001D88","sdCapacity":7,"token":"x"}`
)

// mqttClient publishes to the server and keeps what it gets
func mqttClient(s *a9.Server, id string) (publish func(topic, payload string), got chan string) {
	got = make(chan string, 10)
	return func(topic, payload string) {
		s.HandleMQTT(a9.MQTTEvent{
			ClientID: id, Local: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1883}, Topic: topic, Payload: []byte(payload),
			Send: func(topic string, b []byte) { got <- topic + " " + string(b) },
		})
	}, got
}

// The real cloud sends the time when a camera says it is online (#18)
func TestMQTTTime(t *testing.T) {
	publish, got := mqttClient(a9.NewServer(), mqttUID)
	publish(statusT, mqttOnline)
	require.Regexp(t, `^Naxclow/P2P/Users/Device/sub/5c000e001D88 \{"code":216,"ntpTimer":\d{10},"timeZone":-?\d+\}$`, <-got)
	for _, p := range []string{`{"device":"5c000e001D88","status": 0}`, `{"status":1}`, `x`} {
		publish(statusT, p)
		require.Empty(t, got, p)
	}
}

// Firmware 202506101423 learns its TCP server from MQTT and never asks getA9ConfCheck (#18)
func TestMQTTOpen(t *testing.T) {
	s, addr := startServer(t)

	other, otherGot := mqttClient(s, "some-client")
	other("", "")
	require.Empty(t, otherGot, "a ping of a client that is no camera")

	publish, got := mqttClient(s, mqttUID)
	publish(infoT, mqttState)
	require.Regexp(t, `^Naxclow/P2P/Users/Device/sub/5c000e001D88 \{"tcpPort":\d+,"uid":"5c000e001D88","code":240,`+
		`"domain":"v720.naxclow.com","host":"127.0.0.1","pwd":"deadbeef","connectId":"[0-9a-f]{32}","userId":"10000001"\}$`, <-got)
	publish("", "")
	require.Empty(t, got, "not again before the camera had time to connect")

	// the answer to it is not the state of the camera
	publish(infoT, `{"code":241,"errStatus":0,"devicesCode":"5c000e001D88"}`)
	cam, err := fakecam.Dial(addr, mqttUID)
	require.NoError(t, err)
	defer cam.Close()
	require.EqualValues(t, 7, waitDevice(t, s, mqttUID).Info()["sdCapacity"])

	// a restart does not wait for the retry time
	cam.Close()
	require.Eventually(t, func() bool { return s.Get(mqttUID) == nil }, 2*time.Second, 10*time.Millisecond)
	publish("", "")
	require.Empty(t, got, "it was connected for a moment only")
	publish(statusT, mqttOnline)
	require.Contains(t, <-got, `"code":216`)
	publish(infoT, mqttState)
	require.Contains(t, <-got, `"code":240`)

	// it refuses while it still closes its last connection: asked again when it says that it is ready
	publish(infoT, `{"code":241,"errStatus":1,"devicesCode":"5c000e001D88"}`)
	publish("", "")
	require.Empty(t, got, "not in a loop")
	time.Sleep(3100 * time.Millisecond)
	publish(infoT, mqttState)
	require.Contains(t, <-got, `"code":240`)

	// a camera that asks getA9ConfCheck does not need it
	s.HandleAPI(httptest.NewRecorder(), httptest.NewRequest("POST", "/app/api/ApiServer/getA9ConfCheck?devicesCode=5c0015012C00", nil))
	other, otherGot = mqttClient(s, "5c0015012C00")
	other(infoT, `{"devicesCode":"5c0015012C00","devPower":100}`)
	require.Empty(t, otherGot)
}

// Firmware 202506101423 ends its connection about 6 s after each stream. It is asked to come back at
// once, and a stream opened in the meantime waits for it (#18).
func TestMQTTStreamAfterStream(t *testing.T) {
	s, addr := startServer(t)
	var offline atomic.Int32
	s.OnUpdate = func(d *a9.Device) {
		if !d.Online() {
			offline.Add(1)
		}
	}
	got := make(chan string, 10)
	event := a9.MQTTEvent{ClientID: mqttUID, Local: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}, Topic: infoT, Payload: []byte(mqttState)}
	event.Send = func(_ string, b []byte) {
		got <- string(b)
		go func() { // the camera connects 20 ms after the message
			cam, err := fakecam.Dial(addr, mqttUID)
			if err == nil {
				cam.EndAfterStream.Store(int64(6 * time.Second))
				t.Cleanup(cam.Close)
			}
		}()
	}
	s.HandleMQTT(event)
	require.Contains(t, <-got, `"code":240`)
	first := waitDevice(t, s, mqttUID)

	frame := func() {
		asked := time.Now()
		prod, err := s.Dial("a9:" + mqttUID)
		require.NoError(t, err)
		require.Less(t, time.Since(asked), 100*time.Millisecond, "RTSP players get their answer at once")
		media := prod.GetMedias()[0]
		track, err := prod.GetTrack(media, media.Codecs[0])
		require.NoError(t, err)
		frames := make(chan struct{}, 100)
		sender := core.NewSender(media, track.Codec)
		sender.Handler = func(*rtp.Packet) { frames <- struct{}{} }
		sender.HandleRTP(track)
		go func() { _ = prod.Start() }()
		select {
		case <-frames:
		case <-time.After(9 * time.Second):
			t.Fatal("no frame")
		}
		_ = prod.Stop()
	}
	frame()
	require.Eventually(t, func() bool { return !first.Streaming() }, time.Second, 10*time.Millisecond)
	start := time.Now()
	frame() // right after the first one
	require.InDelta(t, 6, time.Since(start).Seconds(), 1.5)
	require.Contains(t, <-got, `"code":240`)
	second := s.Get(mqttUID)
	require.NotSame(t, first, second)
	b, at := second.LastFrame()
	require.NotEmpty(t, b)
	require.WithinDuration(t, time.Now(), at, 2*time.Second)
	require.Zero(t, offline.Load(), "it was gone for a moment only")

}
