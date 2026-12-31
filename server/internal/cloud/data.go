package cloud

import (
	"context"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/diag"
	"github.com/dbuezas/a9-camera-ha-add-on/server/pkg/a9"
	"github.com/rs/zerolog"
)

// Data passes the control (TCP) and data (UDP) channels of the cameras on to the real server and
// records both sides. The cloud gives the address of that server in the answer to getA9ConfCheck, or
// in an MQTT message (code 240, newer firmware). Rewrite puts this machine there, and keeps the real
// address for the relay.
type Data struct {
	Dial  func(ctx context.Context, network, addr string) (net.Conn, error)
	Log   zerolog.Logger
	Trace func(kind, addr string, data map[string]any)
	Host  string // IP announced to the cameras, empty: the IP they connected to
	Port  int

	mu       sync.Mutex
	upstream map[string]string // camera IP -> host:port of the real server
}

var (
	reHost = regexp.MustCompile(`("host"\s*:\s*")([^"]+)(")`)
	rePort = regexp.MustCompile(`("tcpPort"\s*:\s*"?)(\d+)`)
)

// RewriteHTTP is Rewrite for an API answer
func (d *Data) RewriteHTTP(r *http.Request, body []byte) []byte {
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	return d.Rewrite(r.RemoteAddr, local, body)
}

// Rewrite changes the server address in what the cloud sends to a camera. Data without one comes
// back as it is. local is the address of this machine the camera connected to.
func (d *Data) Rewrite(camera string, local net.Addr, body []byte) []byte {
	host, port := reHost.FindSubmatch(body), rePort.FindSubmatch(body)
	if host == nil || port == nil {
		return body
	}
	us := d.Host
	if addr, ok := local.(*net.TCPAddr); ok && us == "" {
		us = addr.IP.String()
	}
	up := net.JoinHostPort(string(host[2]), string(port[2]))
	d.mu.Lock()
	if d.upstream == nil {
		d.upstream = map[string]string{}
	}
	d.upstream[ipOf(camera)] = up
	d.mu.Unlock()
	d.Log.Info().Str("addr", camera).Str("server", up).Msg("[cloud] relay: the camera gets this machine as its server")
	body = reHost.ReplaceAll(body, []byte("${1}"+us+"${3}"))
	return rePort.ReplaceAll(body, []byte("${1}"+strconv.Itoa(d.Port)))
}

func (d *Data) upstreamOf(addr string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.upstream[ipOf(addr)]
}

func ipOf(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

func (d *Data) dial(kind, addr string) net.Conn {
	up := d.upstreamOf(addr)
	if up == "" {
		d.Trace(kind, addr, map[string]any{"packet": "error", "error": "the real server is not known, no getA9ConfCheck or code 240 yet"})
		d.Log.Warn().Str("addr", addr).Msgf("[cloud] relay %s: the real server is not known yet, open live view in the official app", kind)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := d.Dial(ctx, kind, up)
	if err != nil {
		d.Trace(kind, addr, map[string]any{"packet": "error", "error": "upstream: " + err.Error()})
		d.Log.Warn().Err(err).Str("server", up).Msgf("[cloud] relay %s: cannot reach the real server", kind)
		return nil
	}
	d.Trace(kind, addr, map[string]any{"packet": "open", "server": up})
	d.Log.Info().Str("addr", addr).Str("server", up).Msgf("[cloud] relay %s: open", kind)
	return conn
}

// ServeTCP relays the control channel
func (d *Data) ServeTCP(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go d.handleTCP(conn)
	}
}

func (d *Data) handleTCP(cam net.Conn) {
	defer cam.Close()
	addr := cam.RemoteAddr().String()
	real := d.dial("tcp", addr)
	if real == nil {
		return
	}
	defer real.Close()

	rec := d.recorder("tcp", addr)
	done := make(chan struct{}, 2)
	pipe := func(from string, src, dst net.Conn) {
		head := &head{}
		// The copy does not depend on the parser: unknown data still goes through.
		pr, pw := io.Pipe()
		go func() {
			for {
				pkt, err := a9.ReadPacket(pr)
				if err != nil {
					if err != io.EOF {
						rec.add(from, map[string]any{"packet": "error", "error": err.Error(), "first_bytes": head.String()})
					}
					_, _ = io.Copy(io.Discard, pr)
					return
				}
				rec.packet(from, pkt)
			}
		}()
		_, err := io.Copy(dst, io.TeeReader(io.TeeReader(src, head), pw))
		_ = pw.Close()
		r := map[string]any{"packet": "closed", "bytes": head.total(), "first_bytes": head.String()}
		if err != nil {
			r["error"] = err.Error()
		}
		rec.add(from, r)
		done <- struct{}{}
	}
	go pipe("camera", cam, real)
	go pipe("cloud", real, cam)
	<-done // one side is gone: the defers close both
	d.Log.Info().Str("addr", addr).Msg("[cloud] relay tcp: closed")
}

// head keeps the first bytes of a connection, to see what an unknown protocol looks like (#20)
type head struct {
	mu sync.Mutex
	b  []byte
	n  int
}

const maxHead = 200

func (h *head) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.n += len(p)
	h.b = append(h.b, p[:min(len(p), maxHead-len(h.b))]...)
	return len(p), nil
}

func (h *head) total() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n
}

func (h *head) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return quote(h.b)
}

// quote shows the start of binary data. Text in it stays readable, so diag.Redact finds the secrets.
func quote(b []byte) string {
	q := strconv.QuoteToASCII(string(b[:min(len(b), maxHead)]))
	return q[1 : len(q)-1]
}

const udpIdle = 2 * time.Minute

// ServeUDP relays the data channel. Each camera port gets its own socket to the real server.
func (d *Data) ServeUDP(conn *net.UDPConn) error {
	type channel struct {
		up  net.Conn
		rec *recorder
	}
	var mu sync.Mutex
	channels := map[string]*channel{}
	b := make([]byte, 64*1024)
	for {
		n, from, err := conn.ReadFromUDP(b)
		if err != nil {
			return err
		}
		addr := from.String()
		mu.Lock()
		ch := channels[addr]
		mu.Unlock()
		if ch == nil {
			up := d.dial("udp", addr)
			if up == nil {
				continue
			}
			ch = &channel{up: up, rec: d.recorder("udp", addr)}
			mu.Lock()
			channels[addr] = ch
			mu.Unlock()
			go func() {
				defer func() {
					mu.Lock()
					delete(channels, addr)
					mu.Unlock()
					_ = up.Close()
				}()
				b := make([]byte, 64*1024)
				for {
					_ = up.SetReadDeadline(time.Now().Add(udpIdle))
					n, err := up.Read(b)
					if err != nil {
						ch.rec.add("cloud", map[string]any{"packet": "closed", "error": err.Error()})
						return
					}
					ch.rec.datagram("cloud", b[:n])
					_, _ = conn.WriteToUDP(b[:n], from)
				}
			}()
		}
		ch.rec.datagram("camera", b[:n])
		_, _ = ch.up.Write(b[:n])
	}
}

// recorder records every JSON packet, and only the first ones of each other kind.
// Pictures and sound are never recorded, only their size.
type recorder struct {
	d    *Data
	kind string
	addr string

	mu   sync.Mutex
	seen map[string]int
}

const maxSame = 10

func (d *Data) recorder(kind, addr string) *recorder {
	return &recorder{d: d, kind: kind, addr: addr, seen: map[string]int{}}
}

func (r *recorder) add(from string, rec map[string]any) {
	rec["from"] = from
	r.d.Trace(r.kind, r.addr, rec)
}

func (r *recorder) again(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[key]++
	return r.seen[key] > maxSame
}

func (r *recorder) datagram(from string, b []byte) {
	pkt, err := a9.Unmarshal(b)
	if err != nil {
		if !r.again(from + "?") {
			r.add(from, map[string]any{"packet": "unknown", "size": len(b), "first_bytes": quote(b)})
		}
		return
	}
	r.packet(from, pkt)
}

func (r *recorder) packet(from string, pkt *a9.Packet) {
	if pkt.Cmd != a9.CmdJSON && r.again(from+strconv.Itoa(int(pkt.Cmd))) {
		return
	}
	rec := map[string]any{"cmd": pkt.Cmd, "size": len(pkt.Payload), "id": pkt.PkgID}
	if pkt.MsgFlag != 0 || pkt.DealFlag != 0 {
		rec["flags"] = []int{int(pkt.MsgFlag), int(pkt.DealFlag)}
	}
	if fwd := diag.Text(pkt.ForwardID[:]); fwd != "00000000" {
		rec["forward_id"] = fwd
	}
	if pkt.Cmd != a9.CmdJPEG && pkt.Cmd != a9.CmdG711 && len(pkt.Payload) > 0 {
		rec["payload"] = diag.Text(pkt.Payload)
		if pkt.Cmd != a9.CmdJSON {
			rec["payload"] = quote(pkt.Payload) // not known: it could be a picture
		}
	}
	r.add(from, rec)
	r.d.Log.Debug().Str("from", from).Uint16("cmd", pkt.Cmd).Interface("payload", rec["payload"]).Msgf("[cloud] relay %s", r.kind)
}
