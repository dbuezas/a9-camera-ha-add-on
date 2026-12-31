package mqttspy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/diag"
	"github.com/rs/zerolog"
)

// Dial opens the connection to the real broker
type Dial func(ctx context.Context, network, addr string) (net.Conn, error)

// Rewrite may change a message from the broker before the camera gets it
type Rewrite func(camera string, local net.Addr, payload []byte) []byte

// Relay passes each client on to the real broker at upstream and records the packets of
// both directions (#18). The record of a packet from the broker has "from": "cloud".
func Relay(ln net.Listener, upstream string, dial Dial, rewrite Rewrite, log zerolog.Logger, trace Trace) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go relay(conn, upstream, dial, rewrite, log, trace)
	}
}

func relay(cam net.Conn, upstream string, dial Dial, rewrite Rewrite, log zerolog.Logger, trace Trace) {
	defer cam.Close()
	addr := cam.RemoteAddr().String()
	log = log.With().Str("addr", addr).Logger()
	trace(addr, map[string]any{"packet": "tcp-open", "upstream": upstream})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	cloud, err := dial(ctx, "tcp", upstream)
	cancel()
	if err != nil {
		trace(addr, map[string]any{"packet": "error", "error": "upstream: " + err.Error()})
		log.Warn().Err(err).Str("upstream", upstream).Msg("[mqtt] relay: cannot reach the real broker")
		return
	}
	defer cloud.Close()
	log.Info().Str("upstream", upstream).Str("cloud", cloud.RemoteAddr().String()).Msg("[mqtt] relay: client connected")

	var level atomic.Uint32
	level.Store(4) // MQTT 3.1.1 until CONNECT says otherwise
	var wg sync.WaitGroup
	wg.Add(2)
	pipe := func(from string, src, dst net.Conn) {
		defer wg.Done()
		pings := 0
		var change func([]byte) []byte
		if from == "cloud" && rewrite != nil {
			change = func(p []byte) []byte { return rewrite(addr, cam.LocalAddr(), p) }
		}
		err := Sniff(src, dst, &level, change, func(rec map[string]any) {
			if from == "cloud" {
				rec["from"] = "cloud"
			}
			if p := rec["packet"]; p == "ping" || p == "pong" {
				if pings++; pings > 3 {
					return // every 10 s, they would fill the file
				}
			}
			trace(addr, rec)
			log.Info().Str("from", from).Interface("packet", rec["packet"]).Interface("topic", rec["topic"]).
				Interface("payload", rec["payload"]).Msg("[mqtt] relay")
		})
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
			trace(addr, map[string]any{"packet": "error", "from": from, "error": err.Error()})
		}
		log.Info().Err(err).Str("from", from).Msg("[mqtt] relay: closed")
		// one side is gone: close both so the other copy stops too
		_ = cam.Close()
		_ = cloud.Close()
	}
	go pipe("camera", cam, cloud)
	go pipe("cloud", cloud, cam)
	wg.Wait()
}

// Sniff copies MQTT packets from src to dst and gives a record of each to emit. The packets stay
// as they are, unless change (may be nil) returns another payload for a published message.
// level is the MQTT protocol level, shared by both directions of one connection.
func Sniff(src io.Reader, dst io.Writer, level *atomic.Uint32, change func([]byte) []byte, emit func(map[string]any)) error {
	r := bufio.NewReader(src)
	for {
		head, body, raw, err := readRaw(r)
		if err != nil {
			return err
		}
		l := byte(level.Load())
		rec, _ := parse(head>>4, head&0x0f, body, &l)
		if head>>4 == typeConnect {
			level.Store(uint32(l))
		}
		if head>>4 == typePublish && change != nil {
			if p, ok := publishPayload(head&0x0f, body, l); ok {
				if b := change(p); !bytes.Equal(b, p) {
					rec["sent_to_camera"] = diag.Text(b)
					raw = frame(head, append(bytes.Clone(body[:len(body)-len(p)]), b...))
				}
			}
		}
		emit(rec) // before the write: the answer could be recorded first otherwise
		if _, err = dst.Write(raw); err != nil {
			return err
		}
	}
}
