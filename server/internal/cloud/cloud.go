// Package cloud passes camera traffic on to the real Naxclow cloud and records it (#18).
// Relay mode shows what the real cloud sends when the official app opens live view.
package cloud

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/dbuezas/a9-camera-ha-add-on/server/pkg/a9"
	"github.com/rs/zerolog"
)

// DefaultHost gets the requests whose Host is empty or an IP
const DefaultHost = "v720.naxclow.com"

// publicDNS resolves the cloud names. The local DNS points them to this server.
var publicDNS = []string{"1.1.1.1:53", "8.8.8.8:53"}

// Dial connects to addr. A name is resolved with a public DNS server, and an address of
// this machine is refused, so a DNS rewrite to this server does not make a loop.
func Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ip := host
	if net.ParseIP(host) == nil {
		if ip, err = resolve(ctx, host); err != nil {
			return nil, err
		}
	}
	if isLocal(net.ParseIP(ip)) {
		return nil, fmt.Errorf("%s is this machine (%s), not the real cloud", host, ip)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, net.JoinHostPort(ip, port))
}

func resolve(ctx context.Context, host string) (string, error) {
	var errs []error
	for _, server := range publicDNS {
		r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, server)
		}}
		ips, err := r.LookupIP(ctx, "ip4", host)
		if err == nil && len(ips) > 0 {
			return ips[0].String(), nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", server, err))
	}
	return "", fmt.Errorf("resolve %s: %w", host, errors.Join(errs...))
}

func isLocal(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return true
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// HTTP passes camera API requests on to the real cloud and records both sides
type HTTP struct {
	Dial  func(ctx context.Context, network, addr string) (net.Conn, error)
	Log   zerolog.Logger
	Trace func(kind, addr string, data map[string]any)
	// Rewrite may change the answer the camera gets. Nil: same answer.
	Rewrite func(r *http.Request, body []byte) []byte
	// Observe, if set, gets each request and its body before it goes to the cloud
	Observe func(r *http.Request, body []byte)
}

func (h *HTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqBody, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	host := r.Host
	if hn, _, err := net.SplitHostPort(host); err == nil {
		host = hn
	}
	if host == "" || net.ParseIP(host) != nil {
		host = DefaultHost
	}
	url := "http://" + host + r.URL.RequestURI()
	reqText := a9.BodyText(r.Header.Get("Content-Type"), reqBody) // a doorbell sends a photo (#20)
	if h.Observe != nil {
		h.Observe(r, reqBody)
	}
	rec := map[string]any{
		"relay": true, "method": r.Method, "host": r.Host, "url": r.URL.RequestURI(),
		"headers": r.Header, "body": reqText,
	}

	status, header, resBody, err := h.forward(r, url, reqBody)
	if err != nil {
		rec["status"], rec["error"] = http.StatusBadGateway, err.Error()
		h.Trace("http", r.RemoteAddr, rec)
		h.Log.Warn().Err(err).Str("url", url).Msg("[cloud] relay: cannot reach the real cloud")
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	rec["status"], rec["response"] = status, string(resBody)
	if h.Rewrite != nil {
		if b := h.Rewrite(r, resBody); !bytes.Equal(b, resBody) {
			rec["sent_to_camera"] = string(b)
			resBody = b
		}
	}
	h.Trace("http", r.RemoteAddr, rec)
	h.Log.Info().Str("addr", r.RemoteAddr).Str("url", url).Int("status", status).
		Str("request", reqText).Str("response", string(resBody)).Msg("[cloud] relay")

	// Same bytes as the real nginx: "HTTP/1.1 200 " without "OK" (see a9.Server.HandleAPI)
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(status)
		_, _ = w.Write(resBody)
		return
	}
	defer conn.Close()
	var b bytes.Buffer
	fmt.Fprintf(&b, "HTTP/1.1 %d \r\n", status)
	for _, k := range []string{"Server", "Date", "Content-Type"} {
		if v := header.Get(k); v != "" {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\nConnection: close\r\n\r\n", len(resBody))
	b.Write(resBody)
	_, _ = rw.Write(b.Bytes())
	_ = rw.Flush()
}

func (h *HTTP) forward(r *http.Request, url string, body []byte) (int, http.Header, []byte, error) {
	// a client may close its side right after the request, the answer still counts
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header = r.Header.Clone()
	if r.Header.Get("User-Agent") == "" {
		// The cloud closes the connection without an answer when it sees Go's own User-Agent.
		// The cameras send none, and an empty value here means none.
		req.Header.Set("User-Agent", "")
	}
	client := &http.Client{
		Transport: &http.Transport{DialContext: h.Dial, DisableKeepAlives: true},
		// the camera follows redirects itself, if at all
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer res.Body.Close()
	resBody, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, res.Header, resBody, err
}
