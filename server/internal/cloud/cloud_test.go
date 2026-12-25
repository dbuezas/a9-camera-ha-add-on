package cloud

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestHTTPRelay(t *testing.T) {
	var gotHost, gotBody, gotURL string
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotHost, gotBody, gotURL = r.Host, string(b), r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"message":"OK","data":{"tcpPort":29940}}`))
	}))
	defer real.Close()

	var recs []map[string]any
	h := &HTTP{
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, real.Listener.Addr().String())
		},
		Log:   zerolog.Nop(),
		Trace: func(_, _ string, rec map[string]any) { recs = append(recs, rec) },
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	// raw request, so the Host header is the cloud name like the camera sends it
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_, _ = io.WriteString(c, "POST /app/api/ApiServer/getA9ConfCheck?devicesCode=5c000e001D88 HTTP/1.1\r\n"+
		"Host: v720.naxclow.com\r\nContent-Length: 3\r\n\r\nabc")
	raw, err := io.ReadAll(bufio.NewReader(c))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(raw), "HTTP/1.1 200 \r\n"), string(raw))
	require.True(t, strings.HasSuffix(string(raw), `"data":{"tcpPort":29940}}`), string(raw))

	require.Equal(t, "v720.naxclow.com", gotHost)
	require.Equal(t, "abc", gotBody)
	require.Equal(t, "/app/api/ApiServer/getA9ConfCheck?devicesCode=5c000e001D88", gotURL)
	require.Len(t, recs, 1)
	require.Equal(t, 200, recs[0]["status"])
	require.Equal(t, true, recs[0]["relay"])
}

func TestForward(t *testing.T) {
	var gotHost, gotBody, gotVersion, dialed string
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotHost, gotBody, gotVersion = r.Host, string(b), r.Header.Get("version")
		w.WriteHeader(401)
		_, _ = w.Write([]byte("no"))
	}))
	defer real.Close()
	h := &HTTP{Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed = addr
		var d net.Dialer
		return d.DialContext(ctx, network, real.Listener.Addr().String())
	}}
	r := httptest.NewRequest("POST", "http://192.168.1.1/app/api/ApiAlertRecord/a9SendAlertV3", nil)
	r.Header.Set("version", "202603171457")
	status, res, err := h.Forward(r, []byte("devicesCode=x"))
	require.NoError(t, err)
	require.Equal(t, 401, status)
	require.Equal(t, "no", string(res))
	require.Equal(t, "v720.naxclow.com:80", dialed)
	require.Equal(t, "v720.naxclow.com", gotHost)
	require.Equal(t, "devicesCode=x", gotBody)
	require.Equal(t, "202603171457", gotVersion)
}

func TestDialRefusesThisMachine(t *testing.T) {
	_, err := Dial(context.Background(), "tcp", "127.0.0.1:1883")
	require.ErrorContains(t, err, "this machine")
}
