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
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// net/http detaches its dial context from the request so it can pool late
// connections. Keep request cancellation available during egress checks.
type requestContextKey struct{}

type proxy struct {
	ca *inspectionCA
	// The policy is replaced as a whole, never changed. Whoever decides
	// loads it at that moment, the dialer included, so a replacement
	// reaches every later connection, request, and dial.
	policy  atomic.Pointer[policy]
	ruleIDs ruleIDs
	dialer  *upstreamDialer
	roots   *x509.CertPool
	// onBlock is called once for every block, on the goroutine serving the
	// flow. It must return promptly: the client waits for it.
	onBlock func(block)

	mu         sync.Mutex
	transports map[authority]*http.Transport
}

func newProxy(rules []rule, ca *inspectionCA, roots *x509.CertPool, cfg upstreamConfig) (*proxy, error) {
	dialer, err := newUpstreamDialer(cfg)
	if err != nil {
		return nil, err
	}
	p := &proxy{ca: ca, dialer: dialer, roots: roots, transports: make(map[authority]*http.Transport)}
	pol, err := compilePolicy(p.ruleIDs.assign(rules), dialer.hostPorts)
	if err != nil {
		return nil, err
	}
	p.policy.Store(pol)
	dialer.alias = func(a authority, conn outcome) decision { return p.policy.Load().alias(a, conn) }
	checked := make(map[authority]bool)
	for _, listed := range pol.rules() {
		a := listed.authority
		if checked[a] {
			continue
		}
		checked[a] = true
		if err := p.checkServable(a); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// A proxy that lacks what a host in its rules needs from the embedder must
// not start. The first connection would be too late to say so.
func (p *proxy) checkServable(a authority) error {
	conn := p.policy.Load().connection(a).outcome
	if conn == blocked {
		return nil
	}
	if conn == inspected && p.ca == nil {
		return fmt.Errorf("%s requires an inspection CA", a)
	}
	_, err := p.dialer.upstream(a)
	return err
}

// Each authority has its own transport, so a deny can drop that host's
// pooled connections and no others. The rules name every host today, which
// bounds the map; once a rule can match hosts the client names, this needs
// the bound the leaf cache has.
func (p *proxy) transport(a authority) *http.Transport {
	p.mu.Lock()
	defer p.mu.Unlock()
	if tr := p.transports[a]; tr != nil {
		return tr
	}
	up, err := p.dialer.upstream(a)
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if err != nil {
				return nil, err
			}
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
			// The proxy reads a plain request as it reads an inspected one,
			// so both pin the authority and dial alike.
			return p.dialer.dial(ctx, up, inspected)
		},
		TLSClientConfig: &tls.Config{RootCAs: p.roots},
		// The transport would otherwise ask for gzip on its own and undo
		// it: the upstream would get a header the client never sent, and
		// the client a body the upstream never sent.
		DisableCompression:  true,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
	}
	p.transports[a] = tr
	return tr
}

func (p *proxy) closeIdleConnections() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, tr := range p.transports {
		tr.CloseIdleConnections()
	}
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	isConnect := r.Method == http.MethodConnect
	host, port := r.URL.Host, "80"
	if isConnect {
		if r.RequestURI != r.Host {
			p.block(w, &block{code: invalidTarget, reason: "CONNECT requires authority form"})
			return
		}
		host, port = r.Host, "443"
	} else if r.URL.Scheme != "http" || r.URL.User != nil {
		p.block(w, &block{code: invalidTarget, reason: "expected an absolute http URL or CONNECT"})
		return
	}
	a, err := parseAuthority(host, port)
	if err != nil {
		p.block(w, &block{code: invalidTarget, reason: "invalid proxy target"})
		return
	}
	if !isConnect {
		p.forward(w, r, a, "http")
		return
	}
	switch d := p.policy.Load().connection(a); d.outcome {
	case inspected:
		p.serveTLS(w, r, a)
	case tunneled:
		p.serveTunnel(w, r, a)
	default:
		p.block(w, &block{code: d.code, reason: "origin is not allowed", authority: a, rule: d.rule})
	}
}

// serveInner serves one request inside the inspected connection to a.
func (p *proxy) serveInner(w http.ResponseWriter, r *http.Request, a authority) {
	host, err := parseAuthority(r.Host, "443")
	if err != nil || host != a || r.URL.User != nil {
		p.block(w, &block{code: hostMismatch, reason: "request authority differs from CONNECT", authority: a})
		return
	}
	if r.URL.IsAbs() {
		target, err := parseAuthority(r.URL.Host, "443")
		if err != nil || target != a || r.URL.Scheme != "https" {
			p.block(w, &block{code: hostMismatch, reason: "invalid absolute target inside CONNECT", authority: a})
			return
		}
		// net/http prefers the absolute URL and discards the wire Host.
		// In origin form the handler can verify the authority unambiguously.
		p.block(w, &block{code: invalidTarget, reason: "use origin form inside CONNECT", authority: a})
		return
	}
	if r.Method == http.MethodConnect || r.URL.Opaque != "" {
		p.block(w, &block{code: invalidTarget, reason: "unsupported request inside CONNECT", authority: a})
		return
	}
	p.forward(w, r, a, "https")
}

// A condition may wait for the client to send the body it reads.
const conditionReadTimeout = 30 * time.Second

// authorize decides a request by the policy in force once the decision is
// made. The client sets the pace of a body that a condition reads, so a
// policy loaded before that read may have been replaced since, and a deny
// must not miss a request that was held back.
func (p *proxy) authorize(w http.ResponseWriter, r *http.Request, a authority) decision {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(conditionReadTimeout))
	for {
		pol := p.policy.Load()
		d := pol.request(a, r)
		if p.policy.Load() != pol {
			continue
		}
		// After a block the deadline stays: the server reads the rest of
		// the body before it answers. It sets its own for the next request.
		if d.outcome != blocked {
			_ = rc.SetReadDeadline(time.Time{})
		}
		return d
	}
}

// forward asks policy at every request, so a request on a connection that
// is already open is decided by the rules in force when it arrives.
func (p *proxy) forward(w http.ResponseWriter, r *http.Request, a authority, scheme string) {
	if d := p.authorize(w, r, a); d.outcome == blocked {
		reason := "request blocked by policy"
		switch d.code {
		case notAllowlisted, denied:
			reason = "origin is not allowed"
		case requestInvalidPath:
			reason = "request path has a dot segment, an empty segment, or a NUL, which no rule can match"
		}
		p.block(w, &block{code: d.code, reason: reason, authority: a, rule: d.rule})
		return
	}
	rp := httputil.ReverseProxy{
		Transport:    p.transport(a),
		ErrorHandler: p.upstreamError,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out = pr.Out.WithContext(context.WithValue(pr.Out.Context(), requestContextKey{}, pr.Out.Context()))
			pr.Out.URL.Scheme = scheme
			pr.Out.URL.Host = a.String()
			pr.Out.Host = a.String()
			// Path-only policy never parses the query. Preserve signed URLs,
			// including opaque components ReverseProxy cleans before Rewrite.
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			// After a 101 the bytes are relayed unread. A switch to HTTP
			// (h2c) would let the client send requests policy never sees.
			// Clients offer h2c unasked, so drop the offer, not the request.
			if !strings.EqualFold(pr.Out.Header.Get("Upgrade"), "websocket") {
				pr.Out.Header.Del("Connection")
				pr.Out.Header.Del("Upgrade")
			}
		},
	}
	rp.ServeHTTP(w, r)
}

func (p *proxy) serveTunnel(w http.ResponseWriter, r *http.Request, a authority) {
	reach, err := p.dialer.upstream(a)
	if err != nil {
		p.upstreamError(w, r, err)
		return
	}
	up, err := p.dialer.dial(r.Context(), reach, tunneled)
	if err != nil {
		p.upstreamError(w, r, err)
		return
	}
	defer up.Close()
	client := p.acceptConnect(w, r, a)
	if client == nil {
		return
	}
	stop := context.AfterFunc(r.Context(), func() { client.Close(); up.Close() })
	defer stop()
	if !reach.answersToName() {
		relayUnchecked(client, up)
		return
	}
	if blocked := relayChecked(client, up, a.host); blocked != nil {
		blocked.authority = a
		p.block(nil, blocked)
	}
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

func (p *proxy) acceptConnect(w http.ResponseWriter, r *http.Request, a authority) *bufferedConn {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		p.block(w, &block{code: invalidTarget, reason: "CONNECT requires HTTP/1", authority: a})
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

func (p *proxy) serveTLS(w http.ResponseWriter, r *http.Request, a authority) {
	buffered := p.acceptConnect(w, r, a)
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
