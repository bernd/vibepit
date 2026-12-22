package proxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	mdns "github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// answeringDNS serves A queries with the answers in turn, then the last one.
func answeringDNS(t *testing.T, answers ...string) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var queries atomic.Int32
	started := make(chan struct{})
	srv := &mdns.Server{PacketConn: pc, NotifyStartedFunc: func() { close(started) }, Handler: mdns.HandlerFunc(func(w mdns.ResponseWriter, r *mdns.Msg) {
		m := new(mdns.Msg).SetReply(r)
		if r.Question[0].Qtype == mdns.TypeA {
			i := min(int(queries.Add(1)), len(answers)) - 1
			m.Answer = append(m.Answer, &mdns.A{
				Hdr: mdns.RR_Header{Name: r.Question[0].Name, Rrtype: mdns.TypeA, Class: mdns.ClassINET},
				A:   net.ParseIP(answers[i]),
			})
		}
		_ = w.WriteMsg(m)
	})}
	go srv.ActivateAndServe() //nolint:errcheck
	<-started
	t.Cleanup(func() { srv.Shutdown() }) //nolint:errcheck
	return pc.LocalAddr().String()
}

func TestHTTPProxyDNSRebinding(t *testing.T) {
	const public = "203.0.113.1"
	for _, tc := range []struct {
		name      string
		answers   []string
		allowCIDR []string
		status    int
		log       []Action // Oldest first.
	}{
		{"private from the start", []string{"127.0.0.1"}, nil, http.StatusForbidden, []Action{ActionBlock}},
		{"private after the check", []string{public, "127.0.0.1"}, nil, http.StatusForbidden, []Action{ActionAllow, ActionBlock}},
		{"unspecified after the check", []string{public, "0.0.0.0"}, nil, http.StatusForbidden, []Action{ActionAllow, ActionBlock}},
		{"allowed range after the check", []string{public, "127.0.0.1"}, []string{"127.0.0.0/8"}, http.StatusOK, []Action{ActionAllow}},
	} {
		for _, method := range []string{http.MethodGet, http.MethodConnect} {
			t.Run(tc.name+" "+method, func(t *testing.T) {
				var reached atomic.Int32
				backend := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
				backend.Config.ConnState = func(_ net.Conn, s http.ConnState) {
					if s == http.StateNew {
						reached.Add(1)
					}
				}
				backend.Start()
				defer backend.Close()
				_, port, err := net.SplitHostPort(backend.Listener.Addr().String())
				require.NoError(t, err)
				target := "rebind.test:" + port

				al, err := NewHTTPAllowlist([]string{target})
				require.NoError(t, err)
				log := NewLogBuffer(100)
				p := NewHTTPProxy(NewPolicy(al, nil, nil), NewCIDRBlocker(nil, tc.allowCIDR), log, answeringDNS(t, tc.answers...))
				// The exemption for the gateway must not cover other names.
				p.SetHostVibepit("127.0.0.1", nil)
				srv := httptest.NewServer(p.Handler())
				defer srv.Close()

				conn, err := net.Dial("tcp", srv.Listener.Addr().String())
				require.NoError(t, err)
				defer conn.Close()
				require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
				uri := target
				if method == http.MethodGet {
					uri = "http://" + target + "/"
				}
				_, err = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\n\r\n", method, uri, target)
				require.NoError(t, err)
				resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
				if method == http.MethodConnect && len(tc.log) == 1 && tc.status == http.StatusForbidden {
					// A CONNECT blocked before the dial is closed unanswered.
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				} else {
					require.NoError(t, err)
					defer resp.Body.Close()
					require.Equal(t, tc.status, resp.StatusCode)
					if tc.status == http.StatusForbidden {
						body, err := io.ReadAll(resp.Body)
						require.NoError(t, err)
						assert.Contains(t, string(body), "resolves to a blocked IP")
					}
				}
				if tc.status == http.StatusForbidden {
					assert.Zero(t, reached.Load(), "a blocked address must not be connected to")
				}

				var actions []Action
				for _, e := range log.Entries() {
					actions = append(actions, e.Action)
					if e.Action == ActionBlock {
						assert.Equal(t, BlockCIDR, e.Code)
						assert.Equal(t, "rebind.test", e.Domain)
						assert.Equal(t, port, e.Port)
					}
				}
				assert.Equal(t, tc.log, actions)
			})
		}
	}
}
