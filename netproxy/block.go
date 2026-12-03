package netproxy

type blockCode string

const (
	notAllowlisted             blockCode = "not_allowlisted"
	denied                     blockCode = "denied"
	requestNotAllowlisted      blockCode = "request_not_allowlisted"
	requestDenied              blockCode = "request_denied"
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
}

func (b *block) Error() string { return b.reason }
