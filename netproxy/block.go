package netproxy

import (
	"errors"
	"net/http"
)

type blockCode string

const (
	notAllowlisted        blockCode = "not_allowlisted"
	denied                blockCode = "denied"
	requestNotAllowlisted blockCode = "request_not_allowlisted"
	requestDenied         blockCode = "request_denied"
	// No rule can allow such a path, so it must not look like a missing allow.
	requestInvalidPath         blockCode = "request_invalid_path"
	hostMismatch               blockCode = "host_mismatch"
	invalidTarget              blockCode = "invalid_target"
	blockedCIDR                blockCode = "blocked_cidr"
	resolutionFailed           blockCode = "resolution_failed"
	tunnelServerName           blockCode = "tunnel_server_name"
	tunnelEncryptedClientHello blockCode = "tunnel_encrypted_client_hello"
	tunnelInvalidHandshake     blockCode = "tunnel_invalid_handshake"
)

// A block is the outcome of one flow the proxy did not let through. It says
// what happened and to which authority; the method and path of a request
// belong to the flow record that will carry it.
type block struct {
	code       blockCode
	reason     string    // The text the client is answered with.
	authority  authority // Zero when the client's target did not parse.
	serverName string    // The name a tunnel's ClientHello asked for.
	rule       string    // The ID of the rule that blocked, when one did.
}

func (b *block) Error() string { return b.reason }

func (b *block) status() int {
	switch b.code {
	case invalidTarget:
		return http.StatusBadRequest
	case hostMismatch:
		return http.StatusMisdirectedRequest
	}
	return http.StatusForbidden
}

// block is the one place a block leaves the proxy: it is reported, then
// answered. w is nil once the client has its 200 and only closing is left.
func (p *proxy) block(w http.ResponseWriter, b *block) {
	if p.onBlock != nil {
		p.onBlock(*b)
	}
	if w != nil {
		http.Error(w, b.reason, b.status())
	}
}

// An upstream that fails is not a block: the proxy let the flow through.
func (p *proxy) upstreamError(w http.ResponseWriter, _ *http.Request, err error) {
	var blocked *block
	if errors.As(err, &blocked) {
		p.block(w, blocked)
		return
	}
	http.Error(w, "upstream unavailable", http.StatusBadGateway)
}
