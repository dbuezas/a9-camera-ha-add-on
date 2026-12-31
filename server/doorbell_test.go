package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/cloud"
	"github.com/stretchr/testify/require"
)

const (
	bellUID  = "1e2023ABCD8E"
	bellBody = "--XX\r\nContent-Disposition: form-data; name=\"devicesCode\"\r\n\r\n" + bellUID +
		"\r\n--XX\r\nContent-Disposition: form-data; name=\"type\"\r\n\r\n1" +
		"\r\n--XX\r\nContent-Disposition: form-data; name=\"token\"\r\n\r\nSECRETTOKEN" +
		"\r\n--XX\r\nContent-Disposition: form-data; name=\"battery\"\r\n\r\n3984" +
		"\r\n--XX\r\nContent-Disposition: form-data; name=\"file\"; filename=\"ALERTAA.jpg\"\r\nContent-Type: image/jpeg\r\n\r\n\xff\xd8VISITOR" +
		"\r\n--XX--\r\n"
)

func pressBell(t *testing.T, url string) string {
	t.Helper()
	req, _ := http.NewRequest("POST", url+"/app/api/ApiAlertRecord/v6SendAlertV2", strings.NewReader(bellBody))
	req.Host = "home.naxclow.com"
	req.Header.Set("Content-Type", "multipart/form-data; boundary=XX")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

func get(t *testing.T, url string) string {
	t.Helper()
	res, err := http.Get(url)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

// One press reaches the integration (events, photo), and the diagnostics hide the visitor and the token
func TestDoorbellPress(t *testing.T) {
	_, _, url := setup(t)
	res, err := http.Get(url + "/api/events")
	require.NoError(t, err)
	defer res.Body.Close()
	got := make(chan deviceJSON, 100)
	go func() {
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			var d deviceJSON
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok && json.Unmarshal([]byte(data), &d) == nil && d.UID == bellUID {
				got <- d
			}
		}
	}()

	pressBell(t, url)
	select {
	case d := <-got:
		require.False(t, d.Online)
		require.NotNil(t, d.Doorbell.LastRing)
		require.Equal(t, 3984, d.Doorbell.BatteryMV)
	case <-time.After(3 * time.Second):
		t.Fatal("no event")
	}
	require.Equal(t, "\xff\xd8VISITOR", get(t, url+"/dev/"+bellUID+"/photo"))
	require.Equal(t, "\xff\xd8VISITOR", get(t, url+"/dev/"+bellUID+"/snapshot"))
	require.Contains(t, get(t, url+"/api/devices"), bellUID)

	file := get(t, url+"/api/diagnostics")
	require.Contains(t, file, "v6SendAlertV2")
	require.Contains(t, file, "ALERTAA.jpg image/jpeg 9 bytes")
	require.NotContains(t, file, "VISITOR")
	require.NotContains(t, file, "SECRETTOKEN")
	require.NotContains(t, file, bellUID)
}

// In relay mode the whole request goes to the cloud, and the add-on still sees the press
func TestDoorbellRelay(t *testing.T) {
	_, _, url := setup(t)
	var sent string
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = r.Host + " " + string(b)
		_, _ = w.Write([]byte(`{"code":200,"data":{"url":"https://img.example.com/visitor77.jpg"}}`))
	}))
	defer real.Close()
	cloudHTTP = &cloud.HTTP{
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			require.Equal(t, "home.naxclow.com:80", addr)
			var d net.Dialer
			return d.DialContext(ctx, network, real.Listener.Addr().String())
		},
		Log: log, Trace: server.OnTrace, Observe: server.ObserveAPI,
	}
	defer func() { cloudHTTP = nil }()

	before := time.Now()
	require.Contains(t, pressBell(t, url), "visitor77.jpg", "the doorbell gets the answer of the cloud")
	require.Equal(t, "home.naxclow.com "+bellBody, sent)
	d, ok := server.Doorbell(bellUID)
	require.True(t, ok)
	require.True(t, d.RingAt.After(before))

	file := get(t, url+"/api/diagnostics")
	require.Contains(t, file, `"relay": true`)
	for _, secret := range []string{"visitor77", "VISITOR", "SECRETTOKEN"} {
		require.NotContains(t, file, secret)
	}
}
