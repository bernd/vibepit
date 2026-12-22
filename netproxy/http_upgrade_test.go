package netproxy

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The upstream here switches to whatever it is offered, as some servers do
// for h2c. It then echoes, so a relayed switch shows as an echo.
func TestOnlyWebSocketUpgradesReachTheUpstream(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		for _, tc := range []struct {
			name, headers string
			switched      string
		}{
			{"websocket", "Connection: Upgrade\r\nUpgrade: websocket\r\n", "websocket"},
			{"websocket in another case", "Connection: upgrade\r\nUpgrade: WebSocket\r\n", "WebSocket"},
			{"h2c", "Connection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABk\r\n", ""},
			{"h2c after websocket in a list", "Connection: Upgrade\r\nUpgrade: websocket, h2c\r\n", ""},
			{"h2c in a second header", "Connection: Upgrade\r\nUpgrade: websocket\r\nUpgrade: h2c\r\n", "websocket"},
			{"h2c in a first header", "Connection: Upgrade\r\nUpgrade: h2c\r\nUpgrade: websocket\r\n", ""},
			{"unknown protocol", "Connection: Upgrade\r\nUpgrade: other\r\n", ""},
		} {
			t.Run(scheme+" "+tc.name, func(t *testing.T) {
				offered := make(chan http.Header, 1)
				up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					offered <- r.Header
					protocol := r.Header.Get("Upgrade")
					if protocol == "" {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					conn, rw, err := http.NewResponseController(w).Hijack()
					if err != nil {
						return
					}
					defer conn.Close()
					_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+protocol+"\r\n\r\n")
					_, _ = io.Copy(conn, rw)
				}))
				cert, upstreamRoots := testCertificate(t)
				if scheme == "https" {
					up.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
					up.StartTLS()
				} else {
					up.Start()
				}
				t.Cleanup(up.Close)
				_, port, err := net.SplitHostPort(up.Listener.Addr().String())
				require.NoError(t, err)
				authority := net.JoinHostPort("origin.test", port)
				ca, roots := testInspectionCA(t)
				p, err := newLoopbackProxy([]testOrigin{{authority: authority, rules: []rule{{paths: []string{"/public"}}}}}, ca, upstreamRoots)
				require.NoError(t, err)
				t.Cleanup(p.closeIdleConnections)
				server := httptest.NewServer(p)
				t.Cleanup(server.Close)
				proxyURL, err := url.Parse(server.URL)
				require.NoError(t, err)

				conn, err := net.Dial("tcp", proxyURL.Host)
				require.NoError(t, err)
				defer func() { conn.Close() }()
				require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
				target := "http://" + authority + "/public"
				if scheme == "https" {
					target = "/public"
					_, err = io.WriteString(conn, "CONNECT "+authority+" HTTP/1.1\r\nHost: "+authority+"\r\n\r\n")
					require.NoError(t, err)
					resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
					require.NoError(t, err)
					require.Equal(t, http.StatusOK, resp.StatusCode)
					conn = tls.Client(conn, &tls.Config{RootCAs: roots, ServerName: "origin.test"})
				}
				_, err = io.WriteString(conn, "GET "+target+" HTTP/1.1\r\nHost: "+authority+"\r\n"+tc.headers+"\r\n")
				require.NoError(t, err)
				reader := bufio.NewReader(conn)
				resp, err := http.ReadResponse(reader, nil)
				require.NoError(t, err)
				header := <-offered
				if tc.switched == "" {
					require.Equal(t, http.StatusNoContent, resp.StatusCode)
					require.NotContains(t, header, "Upgrade")
					require.NotContains(t, header, "Connection")
					return
				}
				require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
				require.Equal(t, []string{tc.switched}, header["Upgrade"])
				_, err = io.WriteString(conn, "frame")
				require.NoError(t, err)
				echo := make([]byte, len("frame"))
				_, err = io.ReadFull(reader, echo)
				require.NoError(t, err)
				require.Equal(t, "frame", string(echo))
			})
		}
	}
}
