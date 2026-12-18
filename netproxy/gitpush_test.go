package netproxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	zeroID = "0000000000000000000000000000000000000000"
	idA    = "1111111111111111111111111111111111111111"
	idB    = "2222222222222222222222222222222222222222"
)

func pktLine(data string) string { return fmt.Sprintf("%04x%s", len(data)+4, data) }

// pushBody is a receive-pack body: the command list, a flush packet, and
// the start of a pack.
func pushBody(commands ...string) string {
	var b strings.Builder
	for i, command := range commands {
		if i == 0 {
			command += "\x00report-status side-band-64k agent=git/2.47.0"
		}
		b.WriteString(pktLine(command + "\n"))
	}
	return b.String() + "0000PACK\x00\x00\x00\x02"
}

// The push rule of the github-write preset: branches may be created and
// updated, and nothing else.
const branchesOnly = `request.git.updates.all(u, !u.delete && u.ref.startsWith("refs/heads/"))`

func TestGitPushConditions(t *testing.T) {
	const receivePack = "/acme/api.git/git-receive-pack"
	push := func(body string) testRequest {
		return testRequest{method: "POST", target: receivePack, body: body}
	}
	sha256A, sha256Zero := strings.Repeat("a", 64), strings.Repeat("0", 64)
	for _, tc := range []struct {
		name, when string
		request    testRequest
		want       string
	}{
		{"branch update", branchesOnly, push(pushBody(idA + " " + idB + " refs/heads/main")), holds},
		{"branch creation", branchesOnly, push(pushBody(zeroID + " " + idB + " refs/heads/feature/x")), holds},
		{"several branches", branchesOnly, push(pushBody(idA+" "+idB+" refs/heads/a", zeroID+" "+idA+" refs/heads/b")), holds},
		{"branch deletion", branchesOnly, push(pushBody(idA + " " + zeroID + " refs/heads/main")), doesNot},
		{"tag", branchesOnly, push(pushBody(zeroID + " " + idB + " refs/tags/v1")), doesNot},
		{"note", branchesOnly, push(pushBody(idA + " " + idB + " refs/notes/commits")), doesNot},
		{"branch and tag", branchesOnly, push(pushBody(idA+" "+idB+" refs/heads/main", zeroID+" "+idB+" refs/tags/v1")), doesNot},
		{"branch and deletion", branchesOnly, push(pushBody(idA+" "+idB+" refs/heads/main", idA+" "+zeroID+" refs/heads/old")), doesNot},
		{"no updates", branchesOnly, push("0000"), holds},
		{"SHA-256 repository", `request.git.updates.all(u, u.create && !u.delete)`, push(pushBody(sha256Zero + " " + sha256A + " refs/heads/main")), holds},
		{"shallow clone", branchesOnly, push(pktLine("shallow "+idA+"\n") + pushBody(idA+" "+idB+" refs/heads/main")), holds},
		{"command without a line feed", branchesOnly, push(pktLine(idA+" "+idB+" refs/heads/main") + "0000"), holds},

		{"fields", `request.git.updates.size() == 1 && request.git.updates[0].ref == "refs/heads/main" && ` +
			`request.git.updates[0].old == "` + idA + `" && request.git.updates[0].new == "` + idB + `" && ` +
			`!request.git.updates[0].create && !request.git.updates[0].delete`,
			push(pushBody(idA + " " + idB + " refs/heads/main")), holds},
		{"create", `request.git.updates[0].create && !request.git.updates[0].delete`, push(pushBody(zeroID + " " + idB + " refs/heads/main")), holds},
		{"delete", `request.git.updates[0].delete && !request.git.updates[0].create`, push(pushBody(idA + " " + zeroID + " refs/heads/main")), holds},
		{"protected branch", `request.git.updates.exists(u, u.ref == "refs/heads/main")`, push(pushBody(idA+" "+idB+" refs/heads/dev", idA+" "+idB+" refs/heads/main")), holds},
		{"other branch", `request.git.updates.exists(u, u.ref == "refs/heads/main")`, push(pushBody(idA + " " + idB + " refs/heads/dev")), doesNot},

		{"push", `request.git.push`, push("0000"), holds},
		{"push with a misleading content type", branchesOnly,
			testRequest{method: "POST", target: receivePack, header: http.Header{"Content-Type": {"application/json"}}, body: pushBody(idA + " " + zeroID + " refs/heads/main")}, doesNot},
		{"GET is not a push", `request.git.push`, testRequest{target: receivePack}, doesNot},
		{"upload-pack is not a push", `request.git.push`, testRequest{method: "POST", target: "/acme/api.git/git-upload-pack"}, doesNot},
		{"updates of a request that is not a push", branchesOnly, testRequest{method: "POST", target: "/acme/api.git/git-upload-pack", body: pushBody(idA + " " + idB + " refs/heads/main")}, evalFailed},
		{"updates behind the push test", `!request.git.push || ` + branchesOnly, testRequest{method: "POST", target: "/acme/api.git/git-upload-pack"}, holds},
		{"updates behind the push test, reversed", branchesOnly + ` || !request.git.push`, testRequest{method: "POST", target: "/acme/api.git/git-upload-pack"}, holds},
		// One reading of the path is a push and the other is not, so the
		// allow fails and the deny matches.
		{"push under one reading of the path", `request.git.push`, testRequest{method: "POST", target: "/acme/api.git%2Fgit-receive-pack", body: "0000"}, evalFailed},

		// An upstream that ignores case takes these for pushes, so a rule
		// that tests for a push must not read them as anything else.
		{"lower-case method", `request.git.push`, testRequest{method: "post", target: receivePack, body: "0000"}, evalFailed},
		{"upper-case path", `request.git.push`, testRequest{method: "POST", target: "/acme/api.git/GIT-RECEIVE-PACK", body: "0000"}, evalFailed},
		{"deletion with a lower-case method behind the push test", `!request.git.push || ` + branchesOnly,
			testRequest{method: "post", target: receivePack, body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"deletion with a lower-case method behind the push test, reversed", branchesOnly + ` || !request.git.push`,
			testRequest{method: "post", target: receivePack, body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"deletion to an upper-case path behind the push test", `!request.git.push || ` + branchesOnly,
			testRequest{method: "POST", target: "/acme/api.git/Git-Receive-Pack", body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"branch update with a lower-case method behind the push test", `!request.git.push || ` + branchesOnly,
			testRequest{method: "post", target: receivePack, body: pushBody(idA + " " + idB + " refs/heads/main")}, holds},
		{"protected branch with a lower-case method", `request.git.push && request.git.updates.exists(u, u.ref == "refs/heads/main")`,
			testRequest{method: "post", target: receivePack, body: pushBody(idA + " " + idB + " refs/heads/main")}, evalFailed},
		{"other branch with a lower-case method", `request.git.push && request.git.updates.exists(u, u.ref == "refs/heads/main")`,
			testRequest{method: "post", target: receivePack, body: pushBody(idA + " " + idB + " refs/heads/dev")}, doesNot},
		// The Kelvin sign is a third case of the letter k.
		{"deletion to a path in a third case behind the push test", `!request.git.push || ` + branchesOnly,
			testRequest{method: "POST", target: "/acme/api.git/git-receive-pac%E2%84%AA", body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"deletion to a path in a third case", `request.git.push && request.git.updates.exists(u, u.delete)`,
			testRequest{method: "POST", target: "/acme/api.git/git-receive-pac%E2%84%AA", body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		// An upstream may trim what follows the service name, or cut it
		// off as a parameter.
		{"deletion to a path with a trailing space", `!request.git.push || ` + branchesOnly,
			testRequest{method: "POST", target: receivePack + "%20", body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"deletion to a path with an encoded parameter", `!request.git.push || ` + branchesOnly,
			testRequest{method: "POST", target: receivePack + "%3Bx", body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"deletion to a path with an encoded question mark", `!request.git.push || ` + branchesOnly,
			testRequest{method: "POST", target: receivePack + "%3Fx", body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"deletion to a path with a trailing dot", `request.git.push && request.git.updates.exists(u, u.delete)`,
			testRequest{method: "POST", target: receivePack + ".", body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"branch update to a path with a trailing space", `!request.git.push || ` + branchesOnly,
			testRequest{method: "POST", target: receivePack + "%20", body: pushBody(idA + " " + idB + " refs/heads/main")}, holds},
		// One runtime lowers a dotted capital I to "i" and another leaves
		// it, so no table of spellings is right for every upstream.
		{"deletion to a path with a dotted capital I", `!request.git.push || ` + branchesOnly,
			testRequest{method: "POST", target: "/acme/api.git/g%C4%B0t-receive-pack", body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"deletion to a path with a dotless i", `request.git.push && request.git.updates.exists(u, u.delete)`,
			testRequest{method: "POST", target: "/acme/api.git/g%C4%B1t-rece%C4%B1ve-pack", body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"any character outside ASCII in place of a letter", `request.git.push`,
			testRequest{method: "POST", target: "/acme/api.git/git-rece%E2%82%ACve-pack", body: "0000"}, evalFailed},
		{"segment that begins with the service name", `request.git.push`,
			testRequest{method: "POST", target: "/acme/git-receive-pack-tools", body: "0000"}, evalFailed},
		{"deletion to a path with text before the service name", `!request.git.push || ` + branchesOnly,
			testRequest{method: "POST", target: "/acme/api.git/%20git-receive-pack", body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"deletion to a path with a segment after the service name", `request.git.push && request.git.updates.exists(u, u.delete)`,
			testRequest{method: "POST", target: "/acme/api.git/git-receive-pack/x", body: pushBody(idA + " " + zeroID + " refs/heads/main")}, evalFailed},
		{"segments after the service name in another case", `request.git.push`,
			testRequest{method: "POST", target: "/acme/api.git/GIT-RECEIVE-PACK/x/y", body: "0000"}, evalFailed},
		// A segment before the last counts only if it is the name.
		{"repository named after the service", `request.git.push`,
			testRequest{method: "POST", target: "/acme/git-receive-pack-tools.git/issues"}, doesNot},
		{"service name inside a segment", `request.git.push`, testRequest{method: "POST", target: "/acme/xgit-receive-pack"}, doesNot},
		{"another letter in place of one", `request.git.push`, testRequest{method: "POST", target: "/acme/api.git/git-receive-pick"}, doesNot},
		{"shorter segment", `request.git.push`, testRequest{method: "POST", target: "/acme/api.git/git-receive-pac"}, doesNot},
		{"another method in any case is not a push", `request.git.push`, testRequest{method: "put", target: receivePack}, doesNot},

		{"gzip", branchesOnly, testRequest{method: "POST", target: receivePack, header: http.Header{"Content-Encoding": {"gzip"}}, body: gzipped(t, pushBody(idA+" "+idB+" refs/heads/main"))}, holds},
		{"gzip deletion", branchesOnly, testRequest{method: "POST", target: receivePack, header: http.Header{"Content-Encoding": {"GZIP"}}, body: gzipped(t, pushBody(idA+" "+zeroID+" refs/heads/main"))}, doesNot},
		{"gzip command list that inflates past the cap", branchesOnly,
			testRequest{method: "POST", target: receivePack, header: http.Header{"Content-Encoding": {"gzip"}}, body: gzipped(t, strings.Repeat(pktLine(idA+" "+idB+" refs/heads/main\n"), 2000)+"0000")}, evalFailed},
		{"unknown encoding", branchesOnly, testRequest{method: "POST", target: receivePack, header: http.Header{"Content-Encoding": {"deflate"}}, body: pushBody(idA + " " + idB + " refs/heads/main")}, evalFailed},

		{"no flush packet", branchesOnly, push(pktLine(idA + " " + idB + " refs/heads/main\n")), evalFailed},
		{"no flush packet within the cap", branchesOnly, push(strings.Repeat(pktLine(idA+" "+idB+" refs/heads/main\n"), 2000) + "0000"), evalFailed},
		{"empty body", branchesOnly, push(""), evalFailed},
		{"length that is not hex", branchesOnly, push("00zz" + idA + " " + idB + " refs/heads/main\n0000"), evalFailed},
		{"signed length", branchesOnly, push("+0a0" + idA + " " + idB + " refs/heads/main\n0000"), evalFailed},
		{"length shorter than its prefix", branchesOnly, push("0003" + "0000"), evalFailed},
		{"length past the body", branchesOnly, push("00ff" + idA + " " + idB + " refs/heads/main\n0000"), evalFailed},
		{"short object ID", branchesOnly, push(pushBody(idA[:39] + " " + idB + " refs/heads/main")), evalFailed},
		{"object ID that is not hex", branchesOnly, push(pushBody(strings.Repeat("g", 40) + " " + idB + " refs/heads/main")), evalFailed},
		{"upper-case object ID", branchesOnly, push(pushBody(strings.Repeat("A", 40) + " " + idB + " refs/heads/main")), evalFailed},
		{"object IDs of two hashes", branchesOnly, push(pushBody(idA + " " + sha256A + " refs/heads/main")), evalFailed},
		{"missing ref", branchesOnly, push(pushBody(idA + " " + idB)), evalFailed},
		{"shallow line after a command", branchesOnly, push(pushBody(idA+" "+idB+" refs/heads/main", "shallow "+idA)), evalFailed},
		{"signed push", branchesOnly, push(pktLine("push-cert\x00report-status\n") + pktLine("certificate version 0.1\n") + "0000"), evalFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, conditionResult(t, tc.when, tc.request))
		})
	}
}

func TestGitRefNames(t *testing.T) {
	for ref, want := range map[string]bool{
		"refs/heads/main":         true,
		"refs/heads/feature/a.b":  true,
		"refs/heads/a@b":          true,
		"refs/tags/v1.0":          true,
		"refs/heads/ünïcode":      true,
		"refs/heads/a..b":         false,
		"refs/heads//main":        false,
		"refs/heads/main/":        false,
		"refs/heads/a\x01b":       false,
		"refs/heads/a\x7fb":       false,
		"refs/heads/a b":          false,
		"refs/heads/a@{1}":        false,
		"refs/heads/main.lock":    false,
		"refs/heads/a.lock/b":     false,
		"refs/heads/.hidden":      false,
		"refs/heads/main.":        false,
		"refs/heads/a~1":          false,
		"refs/heads/a^":           false,
		"refs/heads/a:b":          false,
		"refs/heads/a?":           false,
		"refs/heads/*":            false,
		"refs/heads/a[1]":         false,
		"refs/heads/a\\b":         false,
		"refs/heads/main\nrefs/x": false,
		"HEAD":                    false,
		"heads/main":              false,
		"refs/":                   false,
		"":                        false,
	} {
		require.Equal(t, want, isRefName(ref), "%q", ref)
		got := conditionResult(t, branchesOnly, testRequest{method: "POST", target: "/r.git/git-receive-pack", body: pushBody(idA + " " + idB + " " + ref)})
		if !want {
			require.Equal(t, evalFailed, got, "%q", ref)
		}
	}
}

// The pack that follows the command list can be any size. It goes upstream
// from the client without passing through memory.
func TestGitPushPackIsNotBuffered(t *testing.T) {
	commands := pushBody(idA + " " + idB + " refs/heads/main")
	commands = commands[:strings.Index(commands, "PACK")]
	pack := strings.Repeat("p", 10*maxConditionBody)
	p, origin := testPolicy(t, rule{methods: []string{"POST"}, paths: []string{"/acme/*/git-receive-pack"}, when: branchesOnly})

	body := &countingReader{reader: strings.NewReader(commands + pack)}
	r := httptest.NewRequest("POST", "/acme/api.git/git-receive-pack", body)
	require.Equal(t, allowed, p.request(origin, r).outcome)
	require.Equal(t, len(commands), body.read)

	got, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	require.Equal(t, commands+pack, string(got))
}

func FuzzGitUpdates(f *testing.F) {
	f.Add(pushBody(idA + " " + idB + " refs/heads/main"))
	f.Add(pktLine("shallow "+idA+"\n") + pushBody(zeroID+" "+idB+" refs/tags/v1"))
	f.Add("0000")
	f.Fuzz(func(t *testing.T, body string) {
		updates, err := parseGitUpdates(strings.NewReader(body))
		if err != nil {
			return
		}
		for _, update := range updates {
			require.True(t, isRefName(update.Ref))
			require.True(t, isObjectID(update.Old) && isObjectID(update.New))
		}
	})
}
