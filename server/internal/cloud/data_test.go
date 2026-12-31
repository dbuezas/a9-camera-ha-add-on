package cloud

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbuezas/a9-camera-ha-add-on/server/pkg/a9"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func pkt(cmd uint16, payload string) []byte {
	return (&a9.Packet{Cmd: cmd, ForwardID: [8]byte{'0', '0', '0', '0', '0', '0', '0', '0'}, Payload: []byte(payload)}).Marshal()
}

// A camera goes through the whole relay: API answer with this machine as the server, then the
// TCP and the UDP channel to the real server
func TestDataRelay(t *testing.T) {
	// the real server: TCP and UDP on one port
	realTCP, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer realTCP.Close()
	realPort := realTCP.Addr().(*net.TCPAddr).Port
	realUDP, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: realPort})
	require.NoError(t, err)
	defer realUDP.Close()
	go func() {
		c, err := realTCP.Accept()
		if err != nil {
			return
		}
		_, _ = a9.ReadPacket(c)
		_, _ = c.Write(pkt(0, `{"code":101,"status":200}`))
	}()
	go func() {
		b := make([]byte, 2048)
		for {
			_, from, err := realUDP.ReadFromUDP(b)
			if err != nil {
				return
			}
			_, _ = realUDP.WriteToUDP(pkt(0, `{"code":21}`), from)
		}
	}()

	var mu sync.Mutex
	var recs []map[string]any
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer tcp.Close()
	port := tcp.Addr().(*net.TCPAddr).Port
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	require.NoError(t, err)
	defer udp.Close()
	d := &Data{
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			require.Equal(t, "real.example:"+strconv.Itoa(realPort), addr)
			var nd net.Dialer
			return nd.DialContext(ctx, network, "127.0.0.1:"+strconv.Itoa(realPort))
		},
		Log:  zerolog.Nop(),
		Port: port,
		Trace: func(kind, _ string, rec map[string]any) {
			mu.Lock()
			defer mu.Unlock()
			rec["kind"] = kind
			recs = append(recs, rec)
		},
	}
	go func() { _ = d.ServeTCP(tcp) }()
	go func() { _ = d.ServeUDP(udp) }()

	// 1. the API answer
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(d.RewriteHTTP(r, []byte(`{"code":200,"data":{"tcpPort":`+strconv.Itoa(realPort)+`,"domain":"v720.naxclow.com","host":"real.example"}}`)))
	}))
	defer api.Close()
	res, err := http.Post(api.URL, "", nil)
	require.NoError(t, err)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	require.Equal(t, `{"code":200,"data":{"tcpPort":`+strconv.Itoa(port)+`,"domain":"v720.naxclow.com","host":"127.0.0.1"}}`, string(b))

	// 2. TCP
	c, err := net.Dial("tcp", tcp.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = c.Write(pkt(0, `{"code":100,"uid":"5c000e001D88"}`))
	p, err := a9.ReadPacket(c)
	require.NoError(t, err)
	require.Equal(t, `{"code":101,"status":200}`, string(p.Payload))

	// 3. UDP: pictures go through, only their size is recorded
	u, err := net.Dial("udp", udp.LocalAddr().String())
	require.NoError(t, err)
	defer u.Close()
	_ = u.SetDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 2048)
	for i := range 15 {
		msg := pkt(a9.CmdJPEG, "PICTURE")
		if i == 0 {
			msg = pkt(0, `{"code":20}`)
		}
		_, _ = u.Write(msg)
		n, err := u.Read(buf)
		require.NoError(t, err)
		p, err := a9.Unmarshal(buf[:n])
		require.NoError(t, err)
		require.Equal(t, `{"code":21}`, string(p.Payload))
	}

	mu.Lock()
	defer mu.Unlock()
	all, _ := json.Marshal(recs)
	s := string(all)
	require.Contains(t, s, `\"code\":100`)
	require.Contains(t, s, `\"code\":101`)
	require.Contains(t, s, `\"code\":20}`)
	require.Contains(t, s, `\"code\":21}`)
	require.NotContains(t, s, "PICTURE")
	require.Equal(t, maxSame, strings.Count(s, `"cmd":1,`))
}

func TestRewriteOnlyServerAddress(t *testing.T) {
	d := &Data{Port: 6123, Log: zerolog.Nop()}
	in := []byte(`{"code":200,"data":{"userInfo_state":1}}`)
	require.Equal(t, in, d.RewriteHTTP(httptest.NewRequest("POST", "/", nil), in))
}

// An unknown protocol still goes through, and the diagnostics show how it starts (#20)
func TestDataRelayUnknown(t *testing.T) {
	realTCP, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer realTCP.Close()
	go func() {
		c, err := realTCP.Accept()
		if err != nil {
			return
		}
		b := make([]byte, 1000)
		_, _ = io.ReadFull(c, b)
		_, _ = c.Write([]byte("PONG"))
		_ = c.Close()
	}()
	recs := make(chan map[string]any, 20)
	d := &Data{
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(ctx, network, realTCP.Addr().String())
		},
		Log: zerolog.Nop(), Port: 1, Trace: func(_, _ string, rec map[string]any) { recs <- rec },
	}
	d.Rewrite("127.0.0.1:1", nil, []byte(`{"host":"real.example","tcpPort":29838}`))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go func() { _ = d.ServeTCP(ln) }()

	c, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = c.Write([]byte("\xaaHELLO" + strings.Repeat("x", 994)))
	b := make([]byte, 4)
	_, err = io.ReadFull(c, b)
	require.NoError(t, err)
	require.Equal(t, "PONG", string(b))

	timeout := time.After(3 * time.Second)
	for {
		select {
		case rec := <-recs:
			if rec["packet"] == "closed" && rec["from"] == "cloud" {
				require.Equal(t, 4, rec["bytes"])
				require.Equal(t, "PONG", rec["first_bytes"])
				return
			}
		case <-timeout:
			t.Fatal("no record")
		}
	}
}
