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
	var gotAgent []string
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotHost, gotBody, gotURL = r.Host, string(b), r.URL.RequestURI()
		gotAgent = r.Header["User-Agent"]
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
	require.Empty(t, gotAgent, "the real cloud closes the connection when it sees Go's User-Agent")
	require.Equal(t, "/app/api/ApiServer/getA9ConfCheck?devicesCode=5c000e001D88", gotURL)
	require.Len(t, recs, 1)
	require.Equal(t, 200, recs[0]["status"])
	require.Equal(t, true, recs[0]["relay"])
}

func TestDialRefusesThisMachine(t *testing.T) {
	_, err := Dial(context.Background(), "tcp", "127.0.0.1:1883")
	require.ErrorContains(t, err, "this machine")
}
