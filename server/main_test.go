package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/mjpeg"
	"github.com/AlexxIT/go2rtc/pkg/rtsp"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/fakecam"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/hub"
	"github.com/dbuezas/a9-camera-ha-add-on/server/pkg/a9"
	"github.com/pion/rtp"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

var (
	once    sync.Once
	camAddr string
	tsURL   string
	nextUID atomic.Int32
)

// setup starts the servers once for all tests, and a new fake camera for each test
func setup(t *testing.T) (*fakecam.Cam, string, string) {
	t.Helper()
	once.Do(func() {
		log = zerolog.Nop()
		server = a9.NewServer()
		server.OnUpdate = bus.publish
		server.OnDoorbell = bus.publishDoorbell
		server.OnSample = sampleFrame
		server.OnTrace = func(kind, addr string, data map[string]any) { diags.Add(kind, addr, data) }
		streams = hub.New(func(name string) (core.Producer, error) { return server.Dial("a9:" + name) })

		var tcp net.Listener
		var udp *net.UDPConn
		for {
			var err error
			tcp, err = net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			if udp, err = net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: tcp.Addr().(*net.TCPAddr).Port}); err == nil {
				break
			}
			_ = tcp.Close()
		}
		go server.ServeTCP(tcp)
		go server.ServeUDP(udp)
		camAddr = tcp.Addr().String()
		server.TCPPort = tcp.Addr().(*net.TCPAddr).Port
		tsURL = httptest.NewServer(routes()).URL
	})

	uid := fmt.Sprintf("0800c00%05d", nextUID.Add(1))
	cam, err := fakecam.Dial(camAddr, uid)
	require.NoError(t, err)
	t.Cleanup(cam.Close)
	require.Eventually(t, func() bool { return server.Get(uid) != nil }, 2*time.Second, 10*time.Millisecond)
	require.Greater(t, len(cam.Frames[0]), 3000, "frames must be split in fragments")
	return cam, uid, tsURL
}

func TestHTTPList(t *testing.T) {
	_, uid, url := setup(t)
	res, err := http.Get(url + "/dev/list")
	require.NoError(t, err)
	defer res.Body.Close()
	var list []map[string]any
	require.NoError(t, json.NewDecoder(res.Body).Decode(&list))
	var found map[string]any
	for _, item := range list {
		if item["uid"] == uid {
			found = item
		}
	}
	require.NotNil(t, found)
	require.Equal(t, "127.0.0.1", found["host"])
}

func TestHTTPHomepage(t *testing.T) {
	_, _, url := setup(t)
	res, err := http.Get(url + "/")
	require.NoError(t, err)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	require.Contains(t, string(b), "<title>A9 Cameras</title>")
}

func TestHTTPSnapshot(t *testing.T) {
	cam, uid, url := setup(t)
	for range 3 { // each snapshot opens and closes the stream
		res, err := http.Get(url + "/dev/" + uid + "/snapshot")
		require.NoError(t, err)
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		require.Equal(t, 200, res.StatusCode)
		require.Equal(t, "image/jpeg", res.Header.Get("Content-Type"))
		_, err = jpeg.Decode(bytes.NewReader(b))
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return cam.Closes.Load() == 3 }, 2*time.Second, 10*time.Millisecond)
	require.False(t, server.Get(uid).Streaming())
}

func TestHTTPSnapshotUnknown(t *testing.T) {
	_, _, url := setup(t)
	res, err := http.Get(url + "/dev/nope/snapshot")
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, res.StatusCode)
}

func TestHTTPMJPEG(t *testing.T) {
	cam, uid, url := setup(t)

	// two viewers share one camera stream
	read := func() (*http.Response, *multipart.Reader) {
		res, err := http.Get(url + "/dev/" + uid + "/live")
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(res.Header.Get("Content-Type"), "multipart/x-mixed-replace"))
		return res, multipart.NewReader(res.Body, "frame")
	}
	res1, mr1 := read()
	res2, mr2 := read()

	for _, mr := range []*multipart.Reader{mr1, mr2, mr1, mr2} {
		part, err := mr.NextPart()
		require.NoError(t, err)
		b, _ := io.ReadAll(part)
		require.True(t, bytes.Equal(b, cam.Frames[0]) || bytes.Equal(b, cam.Frames[1]))
	}
	require.EqualValues(t, 1, cam.Opens.Load(), "one camera stream for two viewers")

	res1.Body.Close()
	time.Sleep(300 * time.Millisecond)
	require.True(t, server.Get(uid).Streaming(), "one viewer left")
	res2.Body.Close()
	require.Eventually(t, func() bool { return !server.Get(uid).Streaming() }, 3*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return cam.Closes.Load() == 1 }, time.Second, 10*time.Millisecond)
}

// ?raw is for the web UI behind HA ingress: same parts, a content type HA does not touch
func TestHTTPMJPEGRaw(t *testing.T) {
	cam, uid, url := setup(t)

	res, err := http.Get(url + "/dev/" + uid + "/live?raw")
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, "application/octet-stream", res.Header.Get("Content-Type"))
	part, err := multipart.NewReader(res.Body, "frame").NextPart()
	require.NoError(t, err)
	b, _ := io.ReadAll(part)
	require.True(t, bytes.Equal(b, cam.Frames[0]) || bytes.Equal(b, cam.Frames[1]))
}

// The camera disconnects while a viewer watches: the viewer must be closed, not hang
func TestHTTPMJPEGCameraGone(t *testing.T) {
	cam, uid, url := setup(t)
	res, err := http.Get(url + "/dev/" + uid + "/live")
	require.NoError(t, err)
	defer res.Body.Close()
	br := bufio.NewReader(res.Body)
	_, err = br.ReadString('\n')
	require.NoError(t, err)

	cam.Close()
	done := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, br); close(done) }()
	select {
	case <-done:
	case <-time.After(35 * time.Second): // TCP read timeout of the camera connection is 30 s
		t.Fatal("viewer still open")
	}
}

func TestHTTPCommand(t *testing.T) {
	cam, uid, url := setup(t)
	res, err := http.Get(url + "/dev/" + uid + "/cmd?code=202&IrLed=1")
	require.NoError(t, err)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	require.JSONEq(t, `{"code":202,"IrLed":1}`, string(b))

	select {
	case c := <-cam.Commands:
		require.EqualValues(t, 202, c["code"])
		require.EqualValues(t, 1, c["IrLed"])
	case <-time.After(2 * time.Second):
		t.Fatal("no command")
	}
}

func TestRTSP(t *testing.T) {
	cam, uid, _ := setup(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go serveRTSP(ln)

	client := rtsp.NewClient("rtsp://" + ln.Addr().String() + "/" + uid)
	require.NoError(t, client.Dial())
	require.NoError(t, client.Describe())

	var kinds []string
	frames := make(chan []byte, 10)
	audio := make(chan int, 10)
	for _, media := range client.Medias {
		kinds = append(kinds, media.Kind+":"+media.Codecs[0].Name)
		track, err := client.GetTrack(media, media.Codecs[0])
		require.NoError(t, err)
		sender := core.NewSender(media, track.Codec)
		if media.Kind == core.KindVideo {
			sender.Handler = mjpeg.RTPDepay(func(p *rtp.Packet) { frames <- p.Payload })
		} else {
			sender.Handler = func(p *rtp.Packet) { audio <- len(p.Payload) }
		}
		sender.HandleRTP(track)
	}
	require.ElementsMatch(t, []string{"video:JPEG", "audio:PCMA"}, kinds)

	require.NoError(t, client.Play())
	go func() { _ = client.Start() }()

	for range 3 {
		select {
		case b := <-frames:
			// RTP JPEG rebuilds the headers, so compare the picture
			img, err := jpeg.Decode(bytes.NewReader(b))
			require.NoError(t, err)
			require.Equal(t, 320, img.Bounds().Dx())
		case <-time.After(5 * time.Second):
			t.Fatal("no rtsp video")
		}
	}
	select {
	case n := <-audio:
		require.Equal(t, 800, n)
	case <-time.After(2 * time.Second):
		t.Fatal("no rtsp audio")
	}

	_ = client.Stop()
	require.Eventually(t, func() bool { return cam.Closes.Load() == 1 }, 3*time.Second, 20*time.Millisecond)
}

func TestRTSPUnknown(t *testing.T) {
	setup(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go serveRTSP(ln)

	client := rtsp.NewClient("rtsp://" + ln.Addr().String() + "/nope")
	require.NoError(t, client.Dial())
	require.Error(t, client.Describe())
	_ = client.Close()
}

func TestAPIEventsAndCommand(t *testing.T) {
	_, uid, url := setup(t)

	res, err := http.Get(url + "/api/events")
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, "text/event-stream", res.Header.Get("Content-Type"))
	events := make(chan map[string]any, 100)
	go func() {
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var d map[string]any
				_ = json.Unmarshal([]byte(data), &d)
				events <- d
			}
		}
	}()

	// waits for an event of this camera that matches
	wait := func(match func(d map[string]any) bool) map[string]any {
		t.Helper()
		timeout := time.After(3 * time.Second)
		for {
			select {
			case d := <-events:
				if d["uid"] == uid && match(d) {
					return d
				}
			case <-timeout:
				t.Fatal("no matching event")
			}
		}
	}

	// the base info asked on connect arrives as an event
	d := wait(func(d map[string]any) bool { return d["info"].(map[string]any)["version"] != nil })
	require.Equal(t, true, d["online"])
	require.EqualValues(t, 0, d["info"].(map[string]any)["IrLed"])

	res2, err := http.Post(url+"/api/devices/"+uid+"/command", "application/json", strings.NewReader(`{"code":202,"IrLed":1}`))
	require.NoError(t, err)
	res2.Body.Close()
	require.Equal(t, http.StatusNoContent, res2.StatusCode)

	// the camera echo updates the state right away
	wait(func(d map[string]any) bool { return d["info"].(map[string]any)["IrLed"] == float64(1) })

	res3, err := http.Get(url + "/api/devices")
	require.NoError(t, err)
	var list []map[string]any
	require.NoError(t, json.NewDecoder(res3.Body).Decode(&list))
	res3.Body.Close()
	for _, d := range list {
		if d["uid"] == uid {
			require.EqualValues(t, 1, d["info"].(map[string]any)["IrLed"])
		}
	}

	res4, err := http.Post(url+"/api/devices/"+uid+"/command", "application/json", strings.NewReader(`[1]`))
	require.NoError(t, err)
	res4.Body.Close()
	require.Equal(t, http.StatusBadRequest, res4.StatusCode)
}

func TestAPIEventsOffline(t *testing.T) {
	cam, uid, url := setup(t)
	res, err := http.Get(url + "/api/events")
	require.NoError(t, err)
	defer res.Body.Close()

	cam.Close()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	deadline := time.Now().Add(3 * time.Second)
	for sc.Scan() && time.Now().Before(deadline) {
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			var d map[string]any
			_ = json.Unmarshal([]byte(data), &d)
			if d["uid"] == uid && d["online"] == false {
				return
			}
		}
	}
	t.Fatal("no offline event")
}

func TestHTTPSnapshotMaxAge(t *testing.T) {
	cam, uid, url := setup(t)
	get := func(q string) []byte {
		res, err := http.Get(url + "/dev/" + uid + "/snapshot" + q)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, 200, res.StatusCode)
		b, _ := io.ReadAll(res.Body)
		return b
	}
	get("")
	require.EqualValues(t, 1, cam.Opens.Load())
	get("?max_age=60") // recent frame, the camera is not asked again
	require.EqualValues(t, 1, cam.Opens.Load())
	time.Sleep(1100 * time.Millisecond)
	get("?max_age=1") // too old
	require.EqualValues(t, 2, cam.Opens.Load())
}

// The diagnostics file has the camera requests, and hides their secrets (values are made up)
func TestDiagnostics(t *testing.T) {
	_, _, url := setup(t)
	res, err := http.Post(url+"/app/api/ApiSysDevices/getDevInfo?devicesCode=5c0015012C00&random=XKVJWJ&token=7b934e6b39", "", nil)
	require.NoError(t, err)
	res.Body.Close()
	res, err = http.Get(url + "/app/new/path?token=abcdef1234")
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 404, res.StatusCode)

	res, err = http.Get(url + "/api/diagnostics")
	require.NoError(t, err)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	require.Contains(t, res.Header.Get("Content-Disposition"), "attachment")
	s := string(b)
	require.Contains(t, s, "getDevInfo?devicesCode=5c0015****00&random=***")
	require.Contains(t, s, "/app/new/path?token=***")
	require.Contains(t, s, `\"userInfo_state\":1`)
	for _, secret := range []string{"7b934e6b39", "XKVJWJ", "abcdef1234", "5c0015012C00"} {
		require.NotContains(t, s, secret)
	}
	var out map[string]any
	require.NoError(t, json.Unmarshal(b, &out))
}

// A camera with firmware 202506101423 from start to picture (#18): it says it is online by MQTT, gets
// the address of its TCP server there, connects, and gives a snapshot
func TestMQTTCamera(t *testing.T) {
	_, _, url := setup(t)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := free.Addr().String()
	free.Close()
	serveMQTT(addr, "", "", nil)

	const uid = "5c000e00AB12"
	str := func(s string) string { return string([]byte{0, byte(len(s))}) + s }
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(c)
	send := func(head byte, body string) {
		b := []byte{head}
		if len(body) > 127 {
			b = append(b, byte(len(body)&0x7f)|0x80, byte(len(body)>>7))
		} else {
			b = append(b, byte(len(body)))
		}
		_, err := c.Write(append(b, body...))
		require.NoError(t, err)
	}
	// next returns the JSON of the next message, other packets are skipped
	next := func() (m map[string]any) {
		for {
			head, err := r.ReadByte()
			require.NoError(t, err)
			n, err := binary.ReadUvarint(r) // same format as the MQTT length
			require.NoError(t, err)
			b := make([]byte, n)
			_, err = io.ReadFull(r, b)
			require.NoError(t, err)
			if head>>4 == 3 {
				topic := string(b[2 : 2+int(b[1])])
				require.Equal(t, "Naxclow/P2P/Users/Device/sub/"+uid, topic)
				require.NoError(t, json.Unmarshal(b[2+int(b[1]):], &m))
				return m
			}
		}
	}
	send(0x10, str("MQTT")+"\x04\x02\x00\x0a"+str(uid))
	send(0x82, "\x00\x01"+str("Naxclow/P2P/Users/Device/sub/"+uid)+"\x00")
	send(0x30, str("Naxclow/P2P/Users/Device/Status")+`{"device":"`+uid+`","token":"x","status": 1}`)
	require.EqualValues(t, 216, next()["code"])
	send(0x30, str("Naxclow/P2P/Users/Device/Info")+`{"devPower":100,"devicesCode":"`+uid+`","version":"202506101423"}`)
	open := next()
	require.EqualValues(t, 240, open["code"])

	cam, err := fakecam.Dial(fmt.Sprintf("%s:%v", open["host"], open["tcpPort"]), uid)
	require.NoError(t, err)
	defer cam.Close()
	require.Eventually(t, func() bool { return server.Get(uid) != nil }, 2*time.Second, 10*time.Millisecond)
	res, err := http.Get(url + "/dev/" + uid + "/snapshot")
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	_, err = jpeg.Decode(res.Body)
	require.NoError(t, err)
}

// With Audio off the RTSP audio track has silence: GStreamer players (GNOME Videos) stay black while a
// track has no data (#18)
func TestRTSPAudioOff(t *testing.T) {
	cam, uid, _ := setup(t)
	require.NoError(t, server.Get(uid).SetAudio(false))
	defer func() { _ = server.Get(uid).SetAudio(true) }()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go serveRTSP(ln)

	client := rtsp.NewClient("rtsp://" + ln.Addr().String() + "/" + uid)
	require.NoError(t, client.Dial())
	defer client.Stop()
	require.NoError(t, client.Describe())
	audio := make(chan *rtp.Packet, 100)
	for _, media := range client.Medias {
		track, err := client.GetTrack(media, media.Codecs[0])
		require.NoError(t, err)
		sender := core.NewSender(media, track.Codec)
		sender.Handler = func(p *rtp.Packet) {
			if media.Kind == core.KindAudio {
				audio <- p
			}
		}
		sender.HandleRTP(track)
	}
	require.NoError(t, client.Play())
	go func() { _ = client.Start() }()

	var first uint32
	for i := range 5 {
		select {
		case p := <-audio:
			require.Equal(t, bytes.Repeat([]byte{0xD5}, 800), p.Payload)
			if i == 0 {
				first = p.Timestamp
			}
			require.EqualValues(t, 800*i, p.Timestamp-first, "no gaps")
		case <-time.After(3 * time.Second):
			t.Fatal("no silence")
		}
	}
	require.LessOrEqual(t, cam.AudioSent.Load(), int32(2), "the camera sends no audio")
}

// The Test button: every step gets pictures, the infrared goes back to what it was
func TestCheck(t *testing.T) {
	cam, uid, url := setup(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go serveRTSP(ln)
	defer func(p int, a, b, c time.Duration) { rtspPort, checkLive, checkRTSP, checkIdle = p, a, b, c }(rtspPort, checkLive, checkRTSP, checkIdle)
	rtspPort = ln.Addr().(*net.TCPAddr).Port
	checkLive, checkRTSP, checkIdle = time.Second, time.Second, 200*time.Millisecond

	before, _ := diags.Snapshot()
	res, err := http.Post(url+"/api/devices/"+uid+"/check", "", nil)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 204, res.StatusCode)
	res, err = http.Post(url+"/api/devices/"+uid+"/check", "", nil)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 409, res.StatusCode)
	require.Eventually(t, func() bool {
		res, err := http.Get(url + "/api/check")
		require.NoError(t, err)
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b) == `{"step":""}`
	}, 20*time.Second, 50*time.Millisecond)

	after, _ := diags.Snapshot()
	var steps []string
	frames := 0
	for _, e := range after[len(before):] {
		rec := e.Data.(map[string]any)
		if e.Kind == "frame" {
			frames++
		}
		if e.Kind != "check" {
			continue
		}
		steps = append(steps, rec["step"].(string))
		require.Nil(t, rec["error"], rec["step"])
		if rec["step"] != "idle" && rec["skipped"] == nil {
			require.NotZero(t, rec["frames"], rec["step"])
			require.Nil(t, rec["last_frame"].(map[string]any)["decode_error"])
		}
	}
	require.Equal(t, []string{"snapshot", "live right after a snapshot", "live with infrared 1", "live with infrared 0", "rtsp", "idle"}, steps)
	require.GreaterOrEqual(t, frames, 5)
	require.EqualValues(t, 1, (<-cam.Commands)["IrLed"])
	require.EqualValues(t, 0, (<-cam.Commands)["IrLed"])
}
