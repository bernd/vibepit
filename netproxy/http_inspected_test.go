package netproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// inspectedFixture serves one inspected origin, origin.test, from a local
// HTTPS upstream.
func inspectedFixture(t *testing.T, rules []requestRule, upstream http.Handler) (proxy *httptest.Server, authority string, roots *x509.CertPool) {
	t.Helper()
	up := httptest.NewUnstartedServer(upstream)
	cert, upstreamRoots := testCertificate(t)
	up.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	up.StartTLS()
	t.Cleanup(up.Close)
	_, port, err := net.SplitHostPort(up.Listener.Addr().String())
	require.NoError(t, err)
	authority = net.JoinHostPort("origin.test", port)
	ca, roots := testInspectionCA(t)
	p, err := newLoopbackProxy([]inspectionOrigin{{authority: authority, rules: rules}}, ca, upstreamRoots)
	require.NoError(t, err)
	t.Cleanup(p.closeIdleConnections)
	proxy = httptest.NewServer(p)
	t.Cleanup(proxy.Close)
	return proxy, authority, roots
}

func proxyClient(t *testing.T, proxy *httptest.Server, roots *x509.CertPool, proto int) *http.Client {
	t.Helper()
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(proto == 2)
	tr := &http.Transport{Proxy: http.ProxyURL(proxyURL), Protocols: &protocols, TLSClientConfig: &tls.Config{RootCAs: roots}}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{
		Transport:     tr,
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// An HTTP/2 client reuses a connection for any host its certificate covers.
// The proxy answers 421 so the client opens a connection of its own.
func TestInspectedConnectionServesOnlyItsAuthority(t *testing.T) {
	for _, proto := range []int{1, 2} {
		t.Run(fmt.Sprintf("HTTP%d", proto), func(t *testing.T) {
			var calls atomic.Int32
			proxy, authority, roots := inspectedFixture(t, []requestRule{{paths: []string{"/**"}}}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			client := proxyClient(t, proxy, roots, proto)
			for _, tc := range []struct {
				host   string
				status int
				calls  int32
			}{
				{authority, http.StatusNoContent, 1},
				{"other.test", http.StatusMisdirectedRequest, 1},
				{authority, http.StatusNoContent, 2},
			} {
				var reused bool
				trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
				req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, "https://"+authority+"/", nil)
				require.NoError(t, err)
				req.Host = tc.host
				resp, err := client.Do(req)
				require.NoError(t, err)
				resp.Body.Close()
				require.Equal(t, proto, resp.ProtoMajor)
				require.Equal(t, tc.status, resp.StatusCode, tc.host)
				require.Equal(t, tc.calls, calls.Load(), tc.host)
				require.Equal(t, tc.calls > 1 || tc.host != authority, reused, "all three requests share one connection")
			}
		})
	}
}

func TestInnerAbsoluteFormTargets(t *testing.T) {
	route := inspectedRoute{authority: "origin.test:443"}
	for _, tc := range []struct {
		target string
		status int
	}{
		// net/http has already discarded the wire Host header in absolute
		// form, so even the right target is not served.
		{"https://origin.test/public", http.StatusBadRequest},
		{"https://other.test/public", http.StatusMisdirectedRequest},
		{"https://origin.test:8443/public", http.StatusMisdirectedRequest},
		{"http://origin.test:443/public", http.StatusMisdirectedRequest},
	} {
		t.Run(tc.target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			req.Host = "origin.test"
			w := httptest.NewRecorder()
			route.serveInner(w, req)
			require.Equal(t, tc.status, w.Code)
		})
	}
}

// A request rule binds the name the request is sent to. A Host header must
// not move an ordinary request to another site on the same server.
func TestPlainRequestGoesUpstreamUnderItsURLHost(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Received-Host", r.Host)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer up.Close()
	_, port, err := net.SplitHostPort(up.Listener.Addr().String())
	require.NoError(t, err)
	authority := net.JoinHostPort("origin.test", port)
	p, err := newLoopbackProxy([]inspectionOrigin{{authority: authority, rules: []requestRule{{}}}}, nil, nil)
	require.NoError(t, err)
	defer p.closeIdleConnections()
	proxy := httptest.NewServer(p)
	defer proxy.Close()

	conn, err := net.DialTimeout("tcp", proxy.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	_, err = fmt.Fprintf(conn, "GET http://%s/ HTTP/1.1\r\nHost: other.test\r\nConnection: close\r\n\r\n", authority)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Equal(t, authority, resp.Header.Get("Received-Host"))
}

// The hello bytes net/http read along with the CONNECT line must reach the
// proxy's own TLS handshake.
func TestPrefetchedInspectedHello(t *testing.T) {
	proxy, authority, roots := inspectedFixture(t, []requestRule{{paths: []string{"/public"}}}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	raw, err := net.DialTimeout("tcp", proxy.Listener.Addr().String(), time.Second)
	require.NoError(t, err)
	defer raw.Close()
	require.NoError(t, raw.SetDeadline(time.Now().Add(3*time.Second)))
	c := tls.Client(&earlyConnect{Conn: raw, authority: authority, reader: bufio.NewReader(raw)}, &tls.Config{ServerName: "origin.test", RootCAs: roots})
	require.NoError(t, c.Handshake())
	require.Equal(t, []string{"origin.test"}, c.ConnectionState().PeerCertificates[0].DNSNames)
	_, err = fmt.Fprintf(c, "GET /public HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", authority)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}

func TestProxyDoesNotFollowRedirects(t *testing.T) {
	var calls atomic.Int32
	proxy, authority, roots := inspectedFixture(t, []requestRule{{paths: []string{"/**"}}}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	resp, err := proxyClient(t, proxy, roots, 1).Get("https://" + authority + "/")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	require.Equal(t, "/elsewhere", resp.Header.Get("Location"))
	require.EqualValues(t, 1, calls.Load())
}

func TestClientDisconnectEndsUpstreamRequest(t *testing.T) {
	for _, proto := range []int{1, 2} {
		t.Run(fmt.Sprintf("HTTP%d", proto), func(t *testing.T) {
			started, ended := make(chan struct{}), make(chan struct{})
			proxy, authority, roots := inspectedFixture(t, []requestRule{{paths: []string{"/**"}}}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				<-r.Context().Done()
				close(ended)
			}))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+authority+"/", nil)
			require.NoError(t, err)
			client := proxyClient(t, proxy, roots, proto)
			go func() {
				if resp, err := client.Do(req); err == nil {
					resp.Body.Close()
				}
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("upstream never received the request")
			}
			cancel()
			select {
			case <-ended:
			case <-time.After(3 * time.Second):
				t.Fatal("upstream request outlived the client")
			}
		})
	}
}

func TestConnectToBlockedAddressIsBlocked(t *testing.T) {
	cfg := upstreamConfig{resolver: resolveFunc(func(context.Context, string) (Resolution, error) {
		return Resolution{Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.8")}}, nil
	})}
	p, err := newInspectionProxy([]inspectionOrigin{{authority: "origin.test:443", rules: []requestRule{{}}}}, nil, nil, cfg)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest(http.MethodConnect, "origin.test:443", nil))
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Contains(t, w.Body.String(), "blocked IP address 10.0.0.8")
}

type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	close sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error   { l.close.Do(func() { close(l.done) }); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// An inspected connection that sends nothing must not hold its resources.
// In-memory connections let the timers run on the fake clock.
func TestInspectedConnectionTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name, sent string
		answered   bool
		limit      time.Duration
	}{
		{"stalled request header", "GET /public HTTP/1.1\r\n", false, 10 * time.Second},
		{"idle after a response", "GET /private HTTP/1.1\r\nHost: origin.test\r\n\r\n", true, 90 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ca, roots := testInspectionCA(t)
				p, err := newLoopbackProxy([]inspectionOrigin{{authority: "origin.test:443", rules: []requestRule{{paths: []string{"/public"}}}}}, ca, nil)
				require.NoError(t, err)
				ln := &pipeListener{conns: make(chan net.Conn, 1), done: make(chan struct{})}
				outer := &http.Server{Handler: p}
				go outer.Serve(ln)
				defer outer.Close()
				client, server := net.Pipe()
				defer client.Close()
				ln.conns <- server

				_, err = io.WriteString(client, "CONNECT origin.test:443 HTTP/1.1\r\nHost: origin.test:443\r\n\r\n")
				require.NoError(t, err)
				reader := bufio.NewReader(client)
				resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				// A pipe has no buffer, and a TLS 1.3 server writes session
				// tickets that nobody would be reading yet.
				c := tls.Client(&readConn{Conn: client, reader: reader}, &tls.Config{ServerName: "origin.test", RootCAs: roots, MaxVersion: tls.VersionTLS12})
				require.NoError(t, c.Handshake())
				_, err = io.WriteString(c, tc.sent)
				require.NoError(t, err)
				inner := bufio.NewReader(c)
				if tc.answered {
					resp, err := http.ReadResponse(inner, nil)
					require.NoError(t, err)
					_, err = io.Copy(io.Discard, resp.Body)
					require.NoError(t, err)
					require.Equal(t, http.StatusForbidden, resp.StatusCode)
				}
				closed := make(chan struct{})
				go func() { defer close(closed); io.Copy(io.Discard, inner) }()

				time.Sleep(tc.limit - time.Second)
				synctest.Wait()
				select {
				case <-closed:
					t.Fatal("connection closed before its timeout")
				default:
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				select {
				case <-closed:
				default:
					t.Fatal("connection outlived its timeout")
				}
			})
		})
	}
}
