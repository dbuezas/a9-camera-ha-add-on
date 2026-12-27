// Package mqttspy is a tiny MQTT broker for cameras. Newer firmware (2025) needs one on port 1883
// (#18, #19). It accepts every client, grants every subscription, sends nothing on its own and
// records what the clients send.
package mqttspy

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/diag"
	"github.com/rs/zerolog"
)

const maxPacket = 256 * 1024

// MQTT packet types
const (
	typeConnect     = 1
	typeConnack     = 2
	typePublish     = 3
	typePuback      = 4
	typePubrec      = 5
	typePubrel      = 6
	typePubcomp     = 7
	typeSubscribe   = 8
	typeSuback      = 9
	typeUnsubscribe = 10
	typeUnsuback    = 11
	typePingreq     = 12
	typePingresp    = 13
	typeDisconnect  = 14
)

// Trace gets one record for each packet a client sends
type Trace func(addr string, data map[string]any)

// Options of Serve
type Options struct {
	// Forward sends the MQTT clients that are not cameras to this broker (#19): the add-on
	// takes port 1883, and the Mosquitto add-on moves to another port. Empty: no forwarding.
	Forward  string
	IsCamera func(clientID, willTopic string) bool
	// OnEvent gets each message a camera publishes and each of its pings
	OnEvent func(Event)
}

// Event is something a client sent. Topic is "" for a ping.
type Event struct {
	ClientID string
	Local    net.Addr // the address of this machine the client connected to
	Topic    string
	Payload  []byte
	// Send publishes a message to this client. It may be called at any time, from any goroutine.
	Send func(topic string, payload []byte)
}

func Serve(ln net.Listener, log zerolog.Logger, trace Trace, opt Options) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go handle(conn, log, trace, opt)
	}
}

func handle(conn net.Conn, log zerolog.Logger, trace Trace, opt Options) {
	defer conn.Close()
	addr := conn.RemoteAddr().String()
	log = log.With().Str("addr", addr).Logger()

	r := bufio.NewReader(conn)
	level := byte(4)  // MQTT 3.1.1 until CONNECT says otherwise
	var mu sync.Mutex // one packet at a time
	write := func(b []byte) error {
		mu.Lock()
		defer mu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, err := conn.Write(b)
		return err
	}
	first := true
	clientID := ""
	for {
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Minute))
		head, body, raw, err := readRaw(r)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				trace(addr, map[string]any{"packet": "error", "error": err.Error()})
			}
			log.Info().Err(err).Msg("[mqtt] client disconnected")
			return
		}
		typ, flags := head>>4, head&0x0f
		rec, reply := parse(typ, flags, body, &level)
		if first {
			first = false
			if opt.Forward != "" && typ == typeConnect && !isCamera(opt, rec) {
				// not a camera: its packets are not recorded, they may hold private data
				log.Debug().Interface("client_id", rec["client_id"]).Str("to", opt.Forward).Msg("[mqtt] forwarding client")
				_ = conn.SetReadDeadline(time.Time{})
				forward(conn, r, raw, opt.Forward, log)
				return
			}
			log.Info().Msg("[mqtt] client connected")
			trace(addr, map[string]any{"packet": "tcp-open"})
		}
		trace(addr, rec)
		ev := log.Info()
		if typ == typePingreq {
			ev = log.Debug() // every few seconds
		}
		ev.Interface("packet", rec["packet"]).Interface("topic", rec["topic"]).
			Interface("client_id", rec["client_id"]).Msg("[mqtt]")
		if b, err := json.Marshal(rec); err == nil {
			log.Debug().RawJSON("packet", b).Msg("[mqtt] packet") // JSON, so the diagnostics file can hide secrets
		}
		if typ == typeConnect {
			clientID, _ = rec["client_id"].(string)
		}
		if reply != nil {
			if err = write(reply); err != nil {
				return
			}
		}
		if (typ == typePublish || typ == typePingreq) && opt.OnEvent != nil {
			l := level
			event := Event{ClientID: clientID, Local: conn.LocalAddr(), Send: func(topic string, payload []byte) {
				rec := map[string]any{"packet": "publish", "from": "server", "topic": topic, "payload": string(payload)}
				ev := log.Info()
				if err := write(publish(topic, payload, l)); err != nil {
					rec["error"] = err.Error()
					ev = log.Warn().Err(err)
				}
				trace(addr, rec)
				ev.Str("topic", topic).Str("payload", string(payload)).Msg("[mqtt] sent")
			}}
			ok := true
			if typ == typePublish {
				event.Topic, _ = rec["topic"].(string)
				event.Payload, ok = publishPayload(flags, body, level)
			}
			if ok {
				opt.OnEvent(event)
			}
		}
		if typ == typeDisconnect {
			return
		}
	}
}

// publish makes a PUBLISH packet, QoS 0
func publish(topic string, payload []byte, level byte) []byte {
	body := binary.BigEndian.AppendUint16(nil, uint16(len(topic)))
	body = append(body, topic...)
	if level >= 5 {
		body = append(body, 0) // no properties
	}
	return frame(typePublish<<4, append(body, payload...))
}

// frame puts the fixed header (type and length) before the body of a packet
func frame(head byte, body []byte) []byte {
	out := []byte{head}
	for n := len(body); ; {
		b := byte(n & 0x7f)
		if n >>= 7; n > 0 {
			out = append(out, b|0x80)
			continue
		}
		return append(append(out, b), body...)
	}
}

// publishPayload returns the payload of a PUBLISH body, as it is
func publishPayload(flags byte, body []byte, level byte) ([]byte, bool) {
	p := &reader{b: body}
	p.str() // topic
	if (flags>>1)&3 > 0 {
		p.next(2)
	}
	if level >= 5 {
		p.props()
	}
	payload := p.rest()
	return payload, p.err == nil
}

func isCamera(opt Options, rec map[string]any) bool {
	id, _ := rec["client_id"].(string)
	will, _ := rec["will_topic"].(string)
	if strings.HasPrefix(will, "Naxclow/") {
		return true
	}
	return opt.IsCamera != nil && opt.IsCamera(id, will)
}

// forward passes a client on to the other broker, as it is. connect is the CONNECT packet
// already read, r holds what came after it.
func forward(conn net.Conn, r *bufio.Reader, connect []byte, to string, log zerolog.Logger) {
	up, err := net.DialTimeout("tcp", to, 5*time.Second)
	if err != nil {
		log.Warn().Err(err).Str("to", to).Msg("[mqtt] cannot reach the broker for non-camera clients")
		return
	}
	defer up.Close()
	if _, err = up.Write(connect); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, r); done <- struct{}{} }()
	go func() { _, _ = io.Copy(conn, up); done <- struct{}{} }()
	<-done // one side is gone: the defers close both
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

// parse describes one packet and makes the answer of a broker that accepts everything
func parse(typ, flags byte, body []byte, level *byte) (map[string]any, []byte) {
	p := &reader{b: body}
	switch typ {
	case typeConnect:
		rec := map[string]any{"packet": "connect"}
		rec["protocol"] = p.str()
		*level = p.byte()
		rec["level"] = *level
		cf := p.byte()
		rec["clean_session"] = cf&0x02 != 0
		rec["keepalive"] = p.u16()
		if *level >= 5 {
			p.props()
		}
		rec["client_id"] = p.str()
		if cf&0x04 != 0 {
			if *level >= 5 {
				p.props()
			}
			rec["will_topic"] = p.str()
			rec["will_payload"] = diag.Text(p.bin())
		}
		if cf&0x80 != 0 {
			rec["username"] = p.str()
		}
		if cf&0x40 != 0 {
			rec["password"] = diag.Text(p.bin())
		}
		p.check(rec)
		if *level >= 5 {
			return rec, []byte{typeConnack << 4, 3, 0, 0, 0}
		}
		return rec, []byte{typeConnack << 4, 2, 0, 0}

	case typePublish:
		qos := (flags >> 1) & 3
		rec := map[string]any{"packet": "publish", "qos": qos, "retain": flags&1 != 0}
		rec["topic"] = p.str()
		var id []byte
		if qos > 0 {
			id = p.next(2)
		}
		if *level >= 5 {
			p.props()
		}
		payload := p.rest()
		rec["size"] = len(payload)
		rec["payload"] = diag.Text(payload)
		p.check(rec)
		switch qos {
		case 1:
			return rec, append([]byte{typePuback << 4, 2}, id...)
		case 2:
			return rec, append([]byte{typePubrec << 4, 2}, id...)
		}
		return rec, nil

	case typePubrel:
		return map[string]any{"packet": "pubrel"}, append([]byte{typePubcomp << 4, 2}, p.next(2)...)

	case typeSubscribe:
		rec := map[string]any{"packet": "subscribe"}
		id := p.next(2)
		if *level >= 5 {
			p.props()
		}
		var topics []string
		for p.err == nil && p.left() > 0 {
			topics = append(topics, p.str())
			p.byte() // options
		}
		rec["topics"] = topics
		p.check(rec)
		ack := append([]byte{}, id...)
		if *level >= 5 {
			ack = append(ack, 0)
		}
		ack = append(ack, make([]byte, len(topics))...) // granted QoS 0 for all
		return rec, append([]byte{typeSuback << 4, byte(len(ack))}, ack...)

	case typeUnsubscribe:
		rec := map[string]any{"packet": "unsubscribe"}
		id := p.next(2)
		if *level >= 5 {
			p.props()
		}
		var topics []string
		for p.err == nil && p.left() > 0 {
			topics = append(topics, p.str())
		}
		rec["topics"] = topics
		ack := append([]byte{}, id...)
		if *level >= 5 {
			ack = append(append(ack, 0), make([]byte, len(topics))...)
		}
		return rec, append([]byte{typeUnsuback << 4, byte(len(ack))}, ack...)

	case typePingreq:
		return map[string]any{"packet": "ping"}, []byte{typePingresp << 4, 0}

	case typeDisconnect:
		return map[string]any{"packet": "disconnect"}, nil

	// packets a broker sends, seen only when relaying to the real one
	case typeConnack:
		return map[string]any{"packet": "connack", "body": diag.Text(body)}, nil
	case typeSuback:
		return map[string]any{"packet": "suback", "body": diag.Text(body)}, nil
	case typeUnsuback:
		return map[string]any{"packet": "unsuback"}, nil
	case typePuback:
		return map[string]any{"packet": "puback"}, nil
	case typePubrec:
		return map[string]any{"packet": "pubrec"}, nil
	case typePubcomp:
		return map[string]any{"packet": "pubcomp"}, nil
	case typePingresp:
		return map[string]any{"packet": "pong"}, nil
	}
	return map[string]any{"packet": "unknown", "type": typ, "flags": flags, "body": diag.Text(body)}, nil
}

// reader reads MQTT fields. After the first error every read returns zero values.
type reader struct {
	b   []byte
	err error
}

func (p *reader) left() int { return len(p.b) }

func (p *reader) next(n int) []byte {
	if p.err != nil || len(p.b) < n {
		p.err = errors.New("packet too short")
		return make([]byte, n)
	}
	v := p.b[:n]
	p.b = p.b[n:]
	return v
}

func (p *reader) byte() byte  { return p.next(1)[0] }
func (p *reader) u16() uint16 { return binary.BigEndian.Uint16(p.next(2)) }
func (p *reader) bin() []byte { return p.next(int(p.u16())) }
func (p *reader) str() string { return string(p.bin()) }

func (p *reader) rest() []byte {
	v := p.b
	p.b = nil
	return v
}

// props skips MQTT 5 properties
func (p *reader) props() {
	n, mul := 0, 1
	for i := 0; i < 4; i++ {
		b := p.byte()
		n += int(b&0x7f) * mul
		if b&0x80 == 0 {
			break
		}
		mul *= 128
	}
	p.next(n)
}

func (p *reader) check(rec map[string]any) {
	if p.err != nil {
		rec["error"] = p.err.Error()
	}
}
