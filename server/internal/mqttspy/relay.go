package mqttspy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

// Dial opens the connection to the real broker
type Dial func(ctx context.Context, network, addr string) (net.Conn, error)

// Relay passes each client on to the real broker at upstream and records the packets of
// both directions (#18). The record of a packet from the broker has "from": "cloud".
func Relay(ln net.Listener, upstream string, dial Dial, log zerolog.Logger, trace Trace) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go relay(conn, upstream, dial, log, trace)
	}
}

func relay(cam net.Conn, upstream string, dial Dial, log zerolog.Logger, trace Trace) {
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
		err := Sniff(src, dst, &level, func(rec map[string]any) {
			if from == "cloud" {
				rec["from"] = "cloud"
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

// Sniff copies MQTT packets from src to dst as they are and gives a record of each to emit.
// level is the MQTT protocol level, shared by both directions of one connection.
func Sniff(src io.Reader, dst io.Writer, level *atomic.Uint32, emit func(map[string]any)) error {
	r := bufio.NewReader(src)
	for {
		head, body, raw, err := readRaw(r)
		if err != nil {
			return err
		}
		if _, err = dst.Write(raw); err != nil {
			return err
		}
		l := byte(level.Load())
		rec, _ := parse(head>>4, head&0x0f, body, &l)
		level.Store(uint32(l))
		emit(rec)
	}
}

// readRaw reads one packet and also returns its bytes as they came
func readRaw(r *bufio.Reader) (head byte, body, raw []byte, err error) {
	head, err = r.ReadByte()
	if err != nil {
		return
	}
	raw = []byte{head}
	n, mul := 0, 1
	for i := 0; ; i++ {
		var b byte
		if b, err = r.ReadByte(); err != nil {
			return
		}
		raw = append(raw, b)
		n += int(b&0x7f) * mul
		if b&0x80 == 0 {
			break
		}
		if i == 3 {
			err = errors.New("bad remaining length")
			return
		}
		mul *= 128
	}
	if n > maxPacket {
		err = errors.New("packet too big")
		return
	}
	body = make([]byte, n)
	if _, err = io.ReadFull(r, body); err != nil {
		return
	}
	raw = append(raw, body...)
	return
}
