// Package netproxy implements request policy for Vibepit's filtering proxy.
package netproxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"sync"
	"time"
)

// net/http detaches its dial context from the request so it can pool late
// connections. Keep request cancellation available during egress checks.
type requestContextKey struct{}

type inspectionProxy struct {
	ca            *inspectionCA
	policy        *policy
	dialer        *upstreamDialer
	roots         *x509.CertPool
	onTunnelBlock func(tunnelBlock)

	mu         sync.Mutex
	transports map[authority]*http.Transport
}

func newInspectionProxy(rules []rule, ca *inspectionCA, roots *x509.CertPool, cfg upstreamConfig) (*inspectionProxy, error) {
	dialer, err := newUpstreamDialer(cfg)
	if err != nil {
		return nil, err
	}
	pol, err := compilePolicy(rules, dialer.hostPorts)
	if err != nil {
		return nil, err
	}
	p := &inspectionProxy{ca: ca, policy: pol, dialer: dialer, roots: roots, transports: make(map[authority]*http.Transport)}
	checked := make(map[authority]bool)
	for _, listed := range pol.rules() {
		a := listed.authority
		if checked[a] {
			continue
		}
		checked[a] = true
		if pol.alias(a, inspected).outcome == blocked {
			dialer.aliasRules[a] = denyHostAlias
		} else if pol.alias(a, tunneled).outcome == blocked {
			dialer.aliasRules[a] = denyTunnelAlias
		}
		if err := p.checkServable(a); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// A proxy that lacks what a host in its rules needs from the embedder must
// not start. The first connection would be too late to say so.
func (p *inspectionProxy) checkServable(a authority) error {
	conn := p.policy.connection(a).outcome
	if conn == blocked {
		return nil
	}
	if conn == inspected && p.ca == nil {
		return fmt.Errorf("%s requires an inspection CA", a)
	}
	hostPort := p.dialer.hostPorts[a]
	if ip, err := netip.ParseAddr(a.host); err == nil {
		if !ip.Is4() {
			return fmt.Errorf("%s requires an IPv4 address", a)
		}
	} else if !hostPort && p.dialer.config.resolver == nil && !p.dialer.config.staticHosts[a.host].IsValid() {
		return fmt.Errorf("missing resolver for %s", a.host)
	}
	if hostPort && !p.dialer.config.gateway.IsValid() {
		return fmt.Errorf("missing gateway for %s", a)
	}
	return nil
}

// Each authority has its own transport, so a deny can drop that host's
// pooled connections and no others. The rules name every host today, which
// bounds the map; once a rule can match hosts the client names, this needs
// the bound the leaf cache has.
func (p *inspectionProxy) transport(a authority) *http.Transport {
	p.mu.Lock()
	defer p.mu.Unlock()
	if tr := p.transports[a]; tr != nil {
		return tr
	}
	hostPort := p.dialer.hostPorts[a]
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if requestCtx, ok := ctx.Value(requestContextKey{}).(context.Context); ok {
				if err := requestCtx.Err(); err != nil {
					return nil, err
				}
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				stop := context.AfterFunc(requestCtx, cancel)
				defer stop()
			}
			return p.dialer.dial(ctx, a.host, a.port, hostPort, false)
		},
		TLSClientConfig:     &tls.Config{RootCAs: p.roots},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
	}
	p.transports[a] = tr
	return tr
}

func (p *inspectionProxy) closeIdleConnections() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, tr := range p.transports {
		tr.CloseIdleConnections()
	}
}

func (p *inspectionProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	isConnect := r.Method == http.MethodConnect
	host, port := r.URL.Host, "80"
	if isConnect {
		if r.RequestURI != r.Host {
			http.Error(w, "CONNECT requires authority form", http.StatusBadRequest)
			return
		}
		host, port = r.Host, "443"
	} else if r.URL.Scheme != "http" || r.URL.User != nil {
		http.Error(w, "expected an absolute http URL or CONNECT", http.StatusBadRequest)
		return
	}
	a, err := parseAuthority(host, port)
	if err != nil {
		http.Error(w, "invalid proxy target", http.StatusBadRequest)
		return
	}
	if !isConnect {
		p.forward(w, r, a, "http")
		return
	}
	switch p.policy.connection(a).outcome {
	case inspected:
		p.serveTLS(w, r, a)
	case tunneled:
		p.serveTunnel(w, r, a)
	default:
		http.Error(w, "origin is not allowed", http.StatusForbidden)
	}
}

// serveInner serves one request inside the inspected connection to a.
func (p *inspectionProxy) serveInner(w http.ResponseWriter, r *http.Request, a authority) {
	host, err := parseAuthority(r.Host, "443")
	if err != nil || host != a || r.URL.User != nil {
		http.Error(w, "request authority differs from CONNECT", http.StatusMisdirectedRequest)
		return
	}
	if r.URL.IsAbs() {
		target, err := parseAuthority(r.URL.Host, "443")
		if err != nil || target != a || r.URL.Scheme != "https" {
			http.Error(w, "invalid absolute target inside CONNECT", http.StatusMisdirectedRequest)
			return
		}
		// net/http prefers the absolute URL and discards the wire Host.
		// In origin form the handler can verify the authority unambiguously.
		http.Error(w, "use origin form inside CONNECT", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodConnect || r.URL.Opaque != "" {
		http.Error(w, "unsupported request inside CONNECT", http.StatusBadRequest)
		return
	}
	p.forward(w, r, a, "https")
}

// forward asks policy at every request, so a request on a connection that
// is already open is decided by the rules in force when it arrives.
func (p *inspectionProxy) forward(w http.ResponseWriter, r *http.Request, a authority, scheme string) {
	if d := p.policy.request(a, r.URL); d.outcome == blocked {
		reason := "request blocked by policy"
		if d.code == hostNotAllowed || d.code == hostDenied {
			reason = "origin is not allowed"
		}
		http.Error(w, reason, http.StatusForbidden)
		return
	}
	proxy := httputil.ReverseProxy{
		Transport:    p.transport(a),
		ErrorHandler: writeUpstreamError,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out = pr.Out.WithContext(context.WithValue(pr.Out.Context(), requestContextKey{}, pr.Out.Context()))
			pr.Out.URL.Scheme = scheme
			pr.Out.URL.Host = a.String()
			pr.Out.Host = a.String()
			// Path-only policy never parses the query. Preserve signed URLs,
			// including opaque components ReverseProxy cleans before Rewrite.
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
		},
	}
	proxy.ServeHTTP(w, r)
}

// Hijack leaves early client bytes in the HTTP server's reader. The TLS
// handshake consumes those bytes before reading directly from the socket.
type bufferedConn struct {
	net.Conn
	reader      io.Reader
	done        chan struct{}
	signalClose func()
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.reader.Read(b) }

func (c *bufferedConn) Close() error {
	defer c.signalClose()
	return c.Conn.Close()
}

// Serve accepts once, starts its connection goroutine, then calls Accept
// again. Wait for that connection to close before returning from the handler.
type singleConnListener struct {
	conn     net.Conn
	accepted bool
	done     chan struct{}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return l.conn, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *singleConnListener) Addr() net.Addr { return l.conn.LocalAddr() }
func (l *singleConnListener) Close() error   { return l.conn.Close() }

func acceptConnect(w http.ResponseWriter, r *http.Request) *bufferedConn {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "CONNECT requires HTTP/1", http.StatusBadRequest)
		return nil
	}

	if _, err := fmt.Fprintf(rw, "HTTP/%d.%d 200 Connection established\r\n\r\n", r.ProtoMajor, r.ProtoMinor); err != nil {
		conn.Close()
		return nil
	}
	if err := rw.Flush(); err != nil {
		conn.Close()
		return nil
	}
	done := make(chan struct{})
	reader := io.MultiReader(io.LimitReader(rw.Reader, int64(rw.Reader.Buffered())), conn)
	return &bufferedConn{Conn: conn, reader: reader, done: done, signalClose: sync.OnceFunc(func() { close(done) })}
}

func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return net.ErrClosed
}

func (p *inspectionProxy) serveTLS(w http.ResponseWriter, r *http.Request, a authority) {
	buffered := acceptConnect(w, r)
	if buffered == nil {
		return
	}
	defer buffered.Close()
	stopClose := context.AfterFunc(r.Context(), func() { buffered.Close() })
	defer stopClose()
	tlsConn := tls.Server(buffered, &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return p.ca.certificate(a.host)
		},
		NextProtos: []string{"h2", "http/1.1"},
	})
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	err := tlsConn.HandshakeContext(ctx)
	cancel()
	if err != nil {
		return
	}
	ln := &singleConnListener{conn: tlsConn, done: buffered.done}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	srv := &http.Server{
		Handler:                      http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { p.serveInner(w, r, a) }),
		BaseContext:                  func(net.Listener) context.Context { return r.Context() },
		DisableGeneralOptionsHandler: true,
		Protocols:                    &protocols,
		ReadHeaderTimeout:            10 * time.Second,
		IdleTimeout:                  90 * time.Second,
	}
	_ = srv.Serve(ln)
}
