package netproxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/cryptobyte"
)

type testHello struct {
	names        []string
	repeatSNI    bool
	ech          bool
	noExtensions bool
	// Real servers answer only a hello they could complete a handshake with.
	tls13 bool
}

// message returns the handshake message, without record framing, so a test
// chooses how it is split into records.
func (h testHello) message(t *testing.T) []byte {
	t.Helper()
	b := cryptobyte.NewBuilder(nil)
	b.AddUint8(clientHello)
	b.AddUint24LengthPrefixed(func(b *cryptobyte.Builder) {
		b.AddUint16(0x0303)
		b.AddBytes(make([]byte, 32))
		b.AddUint8LengthPrefixed(func(b *cryptobyte.Builder) { b.AddBytes(make([]byte, 32)) })
		b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) { b.AddUint16(0x1301) })
		b.AddUint8LengthPrefixed(func(b *cryptobyte.Builder) { b.AddUint8(0) })
		if h.noExtensions {
			return
		}
		b.AddUint16LengthPrefixed(func(ext *cryptobyte.Builder) {
			add := func(id uint16, data func(*cryptobyte.Builder)) {
				ext.AddUint16(id)
				ext.AddUint16LengthPrefixed(data)
			}
			sni := func() {
				add(0, func(b *cryptobyte.Builder) {
					b.AddUint16LengthPrefixed(func(list *cryptobyte.Builder) {
						for _, name := range h.names {
							list.AddUint8(0)
							list.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) { b.AddBytes([]byte(name)) })
						}
					})
				})
			}
			if len(h.names) > 0 {
				sni()
			}
			if h.repeatSNI {
				sni()
			}
			if h.ech {
				add(0xfe0d, func(b *cryptobyte.Builder) { b.AddBytes(make([]byte, 8)) })
			}
			if h.tls13 {
				add(0x002b, func(b *cryptobyte.Builder) {
					b.AddUint8LengthPrefixed(func(b *cryptobyte.Builder) { b.AddUint16(0x0304) })
				})
				add(0x000a, func(b *cryptobyte.Builder) {
					b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) { b.AddUint16(0x001d); b.AddUint16(0x0017) })
				})
				add(0x000d, func(b *cryptobyte.Builder) {
					b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) { b.AddUint16(0x0403); b.AddUint16(0x0804) })
				})
				// An X25519 share alone makes a P-256 server ask for a retry.
				add(0x0033, func(b *cryptobyte.Builder) {
					b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
						b.AddUint16(0x001d)
						b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) { b.AddBytes(make([]byte, 32)) })
					})
				})
			}
		})
	})
	message, err := b.Bytes()
	require.NoError(t, err)
	return message
}

func (h testHello) record(t *testing.T) []byte {
	t.Helper()
	return tlsRecord(handshakeRecord, h.message(t))
}

func testServerHello(t *testing.T, retry bool) []byte {
	t.Helper()
	random := make([]byte, 32)
	if retry {
		random = retryRandom[:]
	}
	b := cryptobyte.NewBuilder(nil)
	b.AddUint8(serverHello)
	b.AddUint24LengthPrefixed(func(b *cryptobyte.Builder) {
		b.AddUint16(0x0303)
		b.AddBytes(random)
		b.AddUint8(0)
		b.AddUint16(0x1301)
		b.AddUint8(0)
	})
	message, err := b.Bytes()
	require.NoError(t, err)
	return tlsRecord(handshakeRecord, message)
}

// rawTunnel opens a name-checked tunnel to a listener the test reads directly,
// so it sees exactly which client bytes the proxy let through.
func rawTunnel(t *testing.T) (client, upstream net.Conn, refusals chan tunnelRefusal, authority string) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	refusals = make(chan tunnelRefusal, 1)
	proxy, authority := wholeHostProxy(t, "origin.test", ln.Addr().String(), func(f tunnelRefusal) { refusals <- f })
	client = openTunnel(t, proxy, authority)
	upstream, err = ln.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { upstream.Close() })
	require.NoError(t, upstream.SetDeadline(time.Now().Add(5*time.Second)))
	return client, upstream, refusals, authority
}

func requireRefusal(t *testing.T, refusals chan tunnelRefusal, want tunnelRefusal) {
	t.Helper()
	select {
	case got := <-refusals:
		require.Equal(t, want, got)
	case <-time.After(2 * time.Second):
		t.Fatal("missing tunnel refusal")
	}
}

func requireNoRefusal(t *testing.T, refusals chan tunnelRefusal) {
	t.Helper()
	select {
	case got := <-refusals:
		t.Fatalf("unexpected tunnel refusal: %+v", got)
	default:
	}
}

func readExactly(t *testing.T, r io.Reader, want []byte) {
	t.Helper()
	got := make([]byte, len(want))
	_, err := io.ReadFull(r, got)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestTunnelRefusesFirstFlightOnTheWire(t *testing.T) {
	origin := testHello{names: []string{"origin.test"}}
	other := testHello{names: []string{"other.test"}}
	oversized := []byte{clientHello, 0x01, 0x00, 0x00} // Declares 64 KiB of body.
	for _, tc := range []struct {
		name       string
		wire       []byte
		code       string
		serverName string
	}{
		{"other name", other.record(t), "tunnel_server_name", "other.test"},
		{"no extensions", testHello{noExtensions: true}.record(t), "tunnel_server_name", ""},
		{"two names", testHello{names: []string{"origin.test", "other.test"}}.record(t), "tunnel_invalid_handshake", ""},
		{"repeated extension", testHello{names: []string{"origin.test"}, repeatSNI: true}.record(t), "tunnel_invalid_handshake", ""},
		// A Go TLS server drops the warning and accepts the hello after it.
		{"warning alert then other name", append(tlsRecord(alertRecord, []byte{1, 0}), other.record(t)...), "tunnel_invalid_handshake", ""},
		{"change cipher spec first", append(tlsRecord(changeCipherSpec, []byte{1}), origin.record(t)...), "tunnel_invalid_handshake", ""},
		{"application data first", append(tlsRecord(applicationData, []byte{0}), origin.record(t)...), "tunnel_invalid_handshake", ""},
		{"SSLv2 hello, two-byte header", []byte{0x80, 0x1f, clientHello, 0x03, 0x01, 0x00, 0x06}, "tunnel_invalid_handshake", ""},
		{"SSLv2 hello, three-byte header", []byte{0x00, 0x1f, 0x00, clientHello, 0x03, 0x01, 0x00}, "tunnel_invalid_handshake", ""},
		{"SSLv2 hello, version 2", []byte{0x80, 0x1f, clientHello, 0x00, 0x02, 0x00, 0x06}, "tunnel_invalid_handshake", ""},
		{"hello over the wire budget", tlsRecord(handshakeRecord, oversized), "tunnel_invalid_handshake", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, upstream, refusals, authority := rawTunnel(t)
			_, err := client.Write(tc.wire)
			require.NoError(t, err)
			requireRefusal(t, refusals, tunnelRefusal{Authority: authority, ServerName: tc.serverName, Code: tc.code})
			forwarded, err := io.ReadAll(upstream)
			require.NoError(t, err)
			require.Empty(t, forwarded)
			// The close may arrive as a reset, since the proxy left bytes unread.
			answered, _ := io.ReadAll(client)
			require.Empty(t, answered)
		})
	}
}

func TestTunnelForwardsFragmentedHelloUnchanged(t *testing.T) {
	message := testHello{names: []string{"origin.test"}}.message(t)
	// The first cut is inside the four-byte handshake header.
	var wire []byte
	for _, part := range [][]byte{message[:2], message[2:40], message[40:]} {
		wire = append(wire, tlsRecord(handshakeRecord, part)...)
	}
	client, upstream, refusals, _ := rawTunnel(t)
	_, err := client.Write(wire)
	require.NoError(t, err)
	readExactly(t, upstream, wire)

	reply := testServerHello(t, false)
	_, err = upstream.Write(reply)
	require.NoError(t, err)
	readExactly(t, client, reply)
	for _, hop := range []struct{ from, to net.Conn }{{client, upstream}, {upstream, client}} {
		_, err = io.WriteString(hop.from, "after the handshake")
		require.NoError(t, err)
		readExactly(t, hop.to, []byte("after the handshake"))
	}
	requireNoRefusal(t, refusals)
}

func TestTunnelChecksHelloAfterRetry(t *testing.T) {
	first := testHello{names: []string{"origin.test"}}.record(t)
	retry := testServerHello(t, true)
	ccs := tlsRecord(changeCipherSpec, []byte{1})
	earlyData := tlsRecord(applicationData, []byte{1, 2, 3})

	// start runs the tunnel up to the point where the client has the retry.
	start := func(t *testing.T) (client, upstream net.Conn, refusals chan tunnelRefusal, authority string) {
		client, upstream, refusals, authority = rawTunnel(t)
		_, err := client.Write(first)
		require.NoError(t, err)
		readExactly(t, upstream, first)
		_, err = upstream.Write(retry)
		require.NoError(t, err)
		readExactly(t, client, retry)
		return
	}

	for _, tc := range []struct {
		name       string
		second     testHello
		code       string
		serverName string
	}{
		// OpenSSL's server takes the name from the second hello.
		{"changed name", testHello{names: []string{"other.test"}}, "tunnel_server_name", "other.test"},
		{"dropped name", testHello{noExtensions: true}, "tunnel_server_name", ""},
		{"ECH", testHello{names: []string{"origin.test"}, ech: true}, "tunnel_encrypted_client_hello", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, upstream, refusals, authority := start(t)
			_, err := client.Write(append(ccs, tc.second.record(t)...))
			require.NoError(t, err)
			requireRefusal(t, refusals, tunnelRefusal{Authority: authority, ServerName: tc.serverName, Code: tc.code})
			// The compatibility record is held with the hello it precedes.
			forwarded, err := io.ReadAll(upstream)
			require.NoError(t, err)
			require.Empty(t, forwarded)
		})
	}

	// Early data counts against the flight's budget, so a client that sent
	// more than fits before a retry is blocked.
	t.Run("early data over the wire budget", func(t *testing.T) {
		client, upstream, refusals, authority := start(t)
		go func() {
			record := tlsRecord(applicationData, make([]byte, 16384))
			for range maxHelloFlight/len(record) + 1 {
				if _, err := client.Write(record); err != nil {
					return
				}
			}
		}()
		requireRefusal(t, refusals, tunnelRefusal{Authority: authority, Code: "tunnel_invalid_handshake"})
		forwarded, err := io.ReadAll(upstream)
		require.NoError(t, err)
		require.Empty(t, forwarded)
	})

	t.Run("kept name after other records", func(t *testing.T) {
		client, upstream, refusals, _ := start(t)
		second := append(append(ccs, earlyData...), testHello{names: []string{"ORIGIN.test"}}.record(t)...)
		_, err := client.Write(second)
		require.NoError(t, err)
		readExactly(t, upstream, second)
		reply := testServerHello(t, false)
		_, err = upstream.Write(reply)
		require.NoError(t, err)
		readExactly(t, client, reply)
		_, err = io.WriteString(client, "after the handshake")
		require.NoError(t, err)
		readExactly(t, upstream, []byte("after the handshake"))
		requireNoRefusal(t, refusals)
	})

	t.Run("second retry", func(t *testing.T) {
		client, upstream, _, _ := start(t)
		second := testHello{names: []string{"origin.test"}}.record(t)
		_, err := client.Write(second)
		require.NoError(t, err)
		readExactly(t, upstream, second)
		_, err = upstream.Write(retry)
		require.NoError(t, err)
		answered, _ := io.ReadAll(client)
		require.Empty(t, answered)
	})
}

// Node's fetch sends CONNECT for http:// URLs, so a tunnel must carry
// cleartext HTTP, whatever site its Host header names.
func TestTunnelCarriesCleartextHTTP(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Received-Host", r.Host)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer up.Close()
	refusals := make(chan tunnelRefusal, 1)
	proxy, authority := wholeHostProxy(t, "origin.test", up.Listener.Addr().String(), func(f tunnelRefusal) { refusals <- f })
	conn := openTunnel(t, proxy, authority)
	_, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: other.test\r\nConnection: close\r\n\r\n")
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Equal(t, "other.test", resp.Header.Get("Received-Host"))
	requireNoRefusal(t, refusals)
}

func TestTunnelHandshakeDeadlines(t *testing.T) {
	// run relays between two in-memory connections, whose deadlines follow
	// the fake clock, and returns the far ends.
	run := func() (client, upstream net.Conn, h *tunnelHandshake, done chan struct{}) {
		client, proxyClient := net.Pipe()
		upstream, proxyUp := net.Pipe()
		h = &tunnelHandshake{client: proxyClient, up: proxyUp, host: "origin.test", replies: make(chan helloReply, 2)}
		done = make(chan struct{})
		go func() {
			defer close(done)
			relayTunnel(proxyClient, proxyUp, h.fromClient, h.fromServer)
		}()
		return
	}
	stalled := func(t *testing.T, sent []byte) {
		synctest.Test(t, func(t *testing.T) {
			client, upstream, h, done := run()
			defer client.Close()
			defer upstream.Close()
			_, err := client.Write(sent)
			require.NoError(t, err)
			time.Sleep(10*time.Second - time.Millisecond)
			synctest.Wait()
			select {
			case <-done:
				t.Fatal("tunnel closed before the handshake deadline")
			default:
			}
			time.Sleep(time.Millisecond)
			<-done
			require.Equal(t, "tunnel_invalid_handshake", h.refusal.Code)
		})
	}

	t.Run("incomplete hello", func(t *testing.T) {
		stalled(t, testHello{names: []string{"origin.test"}}.record(t)[:20])
	})
	t.Run("ambiguous legacy prefix", func(t *testing.T) {
		stalled(t, []byte{0x80})
	})
	t.Run("idle raw protocol has no timer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, upstream, h, done := run()
			defer upstream.Close()
			go client.Write([]byte("SSH-2.0-test\r\n"))
			readExactly(t, upstream, []byte("SSH-2.0-test\r\n"))
			time.Sleep(time.Hour)
			synctest.Wait()
			select {
			case <-done:
				t.Fatal("idle tunnel was closed")
			default:
			}
			require.NoError(t, client.Close())
			<-done
			require.Empty(t, h.refusal.Code)
		})
	})
}
