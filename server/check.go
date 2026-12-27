package main

import (
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/mjpeg"
	"github.com/AlexxIT/go2rtc/pkg/rtsp"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/picture"
	"github.com/dbuezas/a9-camera-ha-add-on/server/pkg/a9"
	"github.com/pion/rtp"
)

// The camera test (#18): one button that uses the camera like a person would (snapshot, live view,
// infrared, RTSP) and puts the numbers in the diagnostics file, so a reporter needs one round.

// times of the test, shorter in the unit tests
var checkLive, checkRTSP, checkIdle = 6 * time.Second, 10 * time.Second, 40 * time.Second

var check struct {
	sync.Mutex
	step string // "" when no test runs
}

func setCheckStep(s string) {
	check.Lock()
	check.step = s
	check.Unlock()
}

// apiCheck starts the test
func apiCheck(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if server.Get(uid) == nil {
		http.Error(w, a9.ErrNotConnected.Error(), http.StatusServiceUnavailable)
		return
	}
	check.Lock()
	busy := check.step != ""
	if !busy {
		check.step = "starting"
	}
	check.Unlock()
	if busy {
		http.Error(w, "a test runs already", http.StatusConflict)
		return
	}
	go runCheck(uid)
	w.WriteHeader(http.StatusNoContent)
}

// apiCheckState tells the page what the test does now
func apiCheckState(w http.ResponseWriter, _ *http.Request) {
	check.Lock()
	defer check.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(mustJSON(map[string]string{"step": check.step}))
}

func runCheck(uid string) {
	defer setCheckStep("")
	step := func(name string, f func(rec map[string]any)) {
		setCheckStep(name)
		rec := map[string]any{"step": name}
		start := time.Now()
		f(rec)
		rec["seconds"] = time.Since(start).Seconds()
		if d := server.Get(uid); d != nil {
			rec["info"], rec["online"] = d.Info(), true
		}
		diags.Add("check", "", rec)
		log.Info().Str("uid", uid).Msgf("[check] %s done", name)
	}

	step("snapshot", func(rec map[string]any) { pull(uid, 10*time.Second, 1, rec) })
	step("live right after a snapshot", func(rec map[string]any) { pull(uid, checkLive, 0, rec) })

	ir := 0 // put it back as it was
	if d := server.Get(uid); d != nil {
		if v, ok := d.Info()["IrLed"].(float64); ok {
			ir = int(v)
		}
	}
	for _, on := range []int{1 - ir, ir} {
		step(fmt.Sprintf("live with infrared %d", on), func(rec map[string]any) {
			timer := time.AfterFunc(checkLive/4, func() {
				if d := server.Get(uid); d != nil {
					d.SendCommand(a9.Obj{{Key: "code", Value: 202}, {Key: "IrLed", Value: on}})
				}
			})
			defer timer.Stop()
			pull(uid, checkLive, 0, rec)
		})
	}

	// The camera may need 6 s to come back after a stream, and players wait less than that
	for try := 1; try <= 3; try++ {
		ok := false
		step("rtsp", func(rec map[string]any) {
			rec["try"] = try
			pullRTSP(uid, rec)
			ok = rec["error"] == nil && rec["frames"] != 0
		})
		if ok {
			break
		}
		time.Sleep(2 * time.Second)
	}

	// Can the camera skip those 6 s? Nobody knows yet (#18).
	step("reconnect at once after a stream", func(rec map[string]any) {
		pull(uid, 10*time.Second, 5, map[string]any{})
		time.Sleep(300 * time.Millisecond) // the camera says that it closed the stream
		start := time.Now()
		if !server.Reopen(uid) {
			rec["skipped"] = "not a camera with MQTT"
			return
		}
		time.Sleep(50 * time.Millisecond)
		for server.Get(uid) == nil && time.Since(start) < 15*time.Second {
			time.Sleep(10 * time.Millisecond)
		}
		rec["connected_after"] = time.Since(start).Seconds()
		pull(uid, checkLive, 0, rec)
	})

	step("idle", func(rec map[string]any) {
		var away time.Duration
		times := 0
		was := true
		const tick = 20 * time.Millisecond
		for end := time.Now().Add(checkIdle); time.Now().Before(end); time.Sleep(tick) {
			on := server.Get(uid) != nil
			if !on {
				away += tick
				if was {
					times++
				}
			}
			was = on
		}
		rec["disconnects"], rec["seconds_away"] = times, away.Seconds()
	})
}

// frameLog keeps the facts of the first and the last frame, and counts gray ones
type frameLog struct {
	mu          sync.Mutex
	start       time.Time
	count, gray int
	first, last []byte
	firstAt     time.Duration
	lastAt      time.Duration
	enough      chan struct{} // closed after want frames
	want        int
}

func newFrameLog(want int) *frameLog {
	return &frameLog{start: time.Now(), enough: make(chan struct{}), want: want}
}

func (f *frameLog) add(b []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last, f.lastAt = append([]byte{}, b...), time.Since(f.start)
	if f.count++; f.count == 1 {
		f.first, f.firstAt = f.last, f.lastAt
	}
	if picture.IsGray(b) {
		f.gray++
	}
	if f.count == f.want {
		close(f.enough)
	}
}

// Write takes one frame, what mjpeg.Consumer writes
func (f *frameLog) Write(b []byte) (int, error) {
	f.add(b)
	return len(b), nil
}

func (f *frameLog) report(rec map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec["frames"], rec["gray_frames"] = f.count, f.gray
	if f.count > 0 {
		rec["first_frame_after"], rec["last_frame_after"] = f.firstAt.Seconds(), f.lastAt.Seconds()
		rec["first_frame"], rec["last_frame"] = picture.Describe(f.first), picture.Describe(f.last)
	}
}

// pull opens the camera like the MJPEG link does, for a time or until it has want frames (0: no limit)
func pull(uid string, d time.Duration, want int, rec map[string]any) {
	f := newFrameLog(want)
	defer f.report(rec)
	cons := mjpeg.NewConsumer()
	stream := streams.Get(uid)
	if err := stream.AddConsumer(cons); err != nil {
		rec["error"] = err.Error()
		return
	}
	rec["open_after"] = time.Since(f.start).Seconds()
	ended := make(chan struct{})
	go func() { _, _ = cons.WriteTo(f); close(ended) }()
	select {
	case <-f.enough:
	case <-time.After(d):
	case <-ended:
		rec["error"] = "the stream ended by itself"
	}
	stream.RemoveConsumer(cons)
	<-ended
}

// pullRTSP opens the camera like an RTSP player does and looks at what such a player gets
func pullRTSP(uid string, rec map[string]any) {
	if rtspPort == 0 {
		rec["error"] = "rtsp is off"
		return
	}
	f := newFrameLog(0)
	defer f.report(rec)
	c := rtsp.NewClient(fmt.Sprintf("rtsp://127.0.0.1:%d/%s", rtspPort, url.PathEscape(uid)))
	c.UserAgent = "a9-cam test"
	c.Timeout = 20
	fail := func(err error) bool {
		if err != nil {
			rec["error"] = err.Error()
		}
		return err != nil
	}
	if fail(c.Dial()) {
		return
	}
	defer c.Stop()
	if fail(c.Describe()) {
		return
	}
	for _, media := range c.Medias {
		if media.Kind != core.KindVideo {
			continue
		}
		track, err := c.GetTrack(media, media.Codecs[0])
		if fail(err) {
			return
		}
		sender := core.NewSender(media, track.Codec)
		sender.Handler = mjpeg.RTPDepay(func(p *rtp.Packet) { f.add(p.Payload) })
		sender.HandleRTP(track)
	}
	if fail(c.Play()) {
		return
	}
	go func() { _ = c.Start() }()
	time.Sleep(checkRTSP)
}

// sampleFrame puts the facts of a frame in the diagnostics file, for each stream anybody opens
func sampleFrame(d *a9.Device, jpeg []byte) {
	go func() {
		rec := picture.Describe(jpeg)
		rec["ir_led"] = d.Info()["IrLed"]
		diags.Add("frame", d.RemoteAddr(), rec)
	}()
}
