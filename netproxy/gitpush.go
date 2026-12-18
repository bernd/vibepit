package netproxy

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"strings"
)

// A gitUpdate is one ref update of a push, as conditions see it. A push
// gets one decision, so an allow asks about all of its updates and a deny
// about any. Old is only what the client says the ref pointed to: whether
// an update is a force push depends on history the proxy does not have, and
// stays for the server's branch protection to decide.
type gitUpdate struct {
	Ref    string `cel:"ref"`
	Old    string `cel:"old"`
	New    string `cel:"new"`
	Create bool   `cel:"create"`
	Delete bool   `cel:"delete"`
}

// readGitUpdates reads no more of the body than the command list, so the
// pack after it streams upstream unbuffered.
func readGitUpdates(b *peekedBody) ([]gitUpdate, error) {
	decoded, _, err := b.decoded()
	if err != nil {
		return nil, err
	}
	return parseGitUpdates(decoded)
}

// parseGitUpdates reads the command list at the start of a receive-pack
// body: pkt-lines up to the first flush packet. It reads nothing after it.
// Git has no protocol v2 for push, so this is the only format.
func parseGitUpdates(body io.Reader) ([]gitUpdate, error) {
	updates := []gitUpdate{}
	for {
		line, flush, err := readPktLine(body)
		if err != nil {
			return nil, err
		}
		if flush {
			return updates, nil
		}
		// Capabilities follow a NUL on the first command.
		if len(updates) == 0 {
			line, _, _ = bytes.Cut(line, []byte{0})
		}
		text := strings.TrimSuffix(string(line), "\n")
		// A push from a shallow clone lists its boundary first.
		if id, shallow := strings.CutPrefix(text, "shallow "); shallow && len(updates) == 0 && isObjectID(id) {
			continue
		}
		update, err := parseRefUpdate(text)
		if err != nil {
			return nil, err
		}
		updates = append(updates, update)
	}
}

func readPktLine(r io.Reader) (line []byte, flush bool, err error) {
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return nil, false, pktLineError(err)
	}
	// ParseUint alone would take a sign or an underscore.
	if _, err := hex.DecodeString(string(prefix[:])); err != nil {
		return nil, false, errors.New("malformed pkt-line length")
	}
	length, _ := strconv.ParseUint(string(prefix[:]), 16, 16)
	if length == 0 {
		return nil, true, nil
	}
	if length <= 4 {
		return nil, false, errors.New("malformed pkt-line length")
	}
	line = make([]byte, length-4)
	if _, err := io.ReadFull(r, line); err != nil {
		return nil, false, pktLineError(err)
	}
	return line, false, nil
}

func pktLineError(err error) error {
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return errors.New("command list ends without a flush packet")
	}
	return err
}

// parseRefUpdate reads one line of the command list: the old object, the
// new object, and the ref.
func parseRefUpdate(text string) (gitUpdate, error) {
	parts := strings.SplitN(text, " ", 3)
	if len(parts) != 3 {
		return gitUpdate{}, errors.New("malformed ref update")
	}
	oldID, newID, ref := parts[0], parts[1], parts[2]
	if !isObjectID(oldID) || !isObjectID(newID) || len(oldID) != len(newID) {
		return gitUpdate{}, errors.New("malformed object ID in ref update")
	}
	if !isRefName(ref) {
		return gitUpdate{}, errors.New("invalid ref name in ref update")
	}
	return gitUpdate{
		Ref: ref, Old: oldID, New: newID,
		Create: strings.Trim(oldID, "0") == "",
		Delete: strings.Trim(newID, "0") == "",
	}, nil
}

// SHA-1 and SHA-256 object IDs in lower-case hex, as git writes them.
func isObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// isRefName applies the rules of git check-ref-format, plus the "refs/"
// prefix receive-pack requires. A server that reads a name differently from
// the condition would update another ref than the one that was decided.
func isRefName(ref string) bool {
	if !strings.HasPrefix(ref, "refs/") || strings.HasSuffix(ref, ".") ||
		strings.Contains(ref, "..") || strings.Contains(ref, "@{") {
		return false
	}
	for _, c := range []byte(ref) {
		if c < 0x20 || c == 0x7f || strings.IndexByte(" ~^:?*[\\", c) >= 0 {
			return false
		}
	}
	for component := range strings.SplitSeq(ref, "/") {
		if component == "" || strings.HasPrefix(component, ".") || strings.HasSuffix(component, ".lock") {
			return false
		}
	}
	return true
}
