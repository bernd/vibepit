package netproxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// heldBody calls release before it returns its last byte, which is when a
// condition is waiting for it.
type heldBody struct {
	text    string
	release func()
}

func (b *heldBody) Read(p []byte) (int, error) {
	switch len(b.text) {
	case 0:
		return 0, io.EOF
	case 1:
		b.release()
	default:
		p = p[:min(len(p), len(b.text)-1)]
	}
	n := copy(p, b.text)
	b.text = b.text[n:]
	return n, nil
}

// deadlineRecorder keeps the read deadline a handler left behind.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	set      bool
	deadline time.Time
}

func (r *deadlineRecorder) SetReadDeadline(t time.Time) error {
	r.set, r.deadline = true, t
	return nil
}

func TestPolicyReplacedWhileAConditionReads(t *testing.T) {
	const body = `{"count": 1}`
	for _, tc := range []struct {
		name   string
		next   []rule
		status int
		code   blockCode
	}{
		{"host deny", []rule{{}, {deny: true}}, http.StatusForbidden, denied},
		{"deny that reads the body", []rule{{}, {deny: true, when: `request.json.count == 1`}}, http.StatusForbidden, requestDenied},
		{"allow withdrawn", nil, http.StatusForbidden, notAllowlisted},
		{"allow that reads the body again", []rule{{when: `request.json.count < 2`}}, http.StatusNoContent, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := &received{}
			up := httptest.NewServer(got)
			defer up.Close()
			_, port, err := net.SplitHostPort(up.Listener.Addr().String())
			require.NoError(t, err)
			origin := net.JoinHostPort("origin.test", port)
			ca, roots := testInspectionCA(t)
			p, err := newLoopbackProxy([]testOrigin{{authority: origin, rules: []rule{{when: `request.json.count == 1`}}}}, ca, roots)
			require.NoError(t, err)
			defer p.closeIdleConnections()
			var reported []block
			p.onBlock = func(b block) { reported = append(reported, b) }
			for i := range tc.next {
				tc.next[i].host = origin
			}
			next, err := compilePolicy(tc.next, nil)
			require.NoError(t, err)

			w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			held := &heldBody{text: body, release: sync.OnceFunc(func() { p.policy.Store(next) })}
			p.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "http://"+origin+"/", held))
			require.Equal(t, tc.status, w.Code)
			requests, bodies := got.take()
			if tc.status == http.StatusNoContent {
				require.Equal(t, []string{body}, bodies)
				require.Empty(t, reported)
				// The limit is on the condition, not on a slow upload.
				require.True(t, w.set)
				require.True(t, w.deadline.IsZero())
				return
			}
			require.Empty(t, requests)
			require.Len(t, reported, 1)
			require.Equal(t, tc.code, reported[0].code)
		})
	}
}

func TestConditionReadTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca, _ := testInspectionCA(t)
		p, err := newLoopbackProxy([]testOrigin{{authority: "origin.test:80", rules: []rule{{when: `request.json.count == 1`}}}}, ca, nil)
		require.NoError(t, err)
		ln := &pipeListener{conns: make(chan net.Conn, 1), done: make(chan struct{})}
		server := &http.Server{Handler: p}
		go server.Serve(ln)
		defer server.Close()
		client, conn := net.Pipe()
		defer client.Close()
		ln.conns <- conn

		start := time.Now()
		_, err = io.WriteString(client, "POST http://origin.test/ HTTP/1.1\r\nHost: origin.test\r\nContent-Length: 100\r\n\r\n{")
		require.NoError(t, err)
		answer, err := io.ReadAll(bufio.NewReader(client))
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(answer), "HTTP/1.1 403 "), "%q", answer)
		// Go's server may linger briefly before it closes the connection.
		require.InDelta(t, conditionReadTimeout, time.Since(start), float64(time.Second))
	})
}
