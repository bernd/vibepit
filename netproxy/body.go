package netproxy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// What conditions may read of a body, encoded and decoded. A body past it
// cannot be read, which fails an allow and matches a deny. A push that
// updates so many refs that its command list is longer, such as a large
// mirror push, therefore matches no allow that reads its updates.
const maxConditionBody = 64 << 10

var errBodyTooLarge = fmt.Errorf("body is larger than %d bytes", maxConditionBody)

// A peekedBody lets conditions read the start of a request body that is
// then forwarded whole. Only what a condition read is held in memory; the
// rest streams from the client.
type peekedBody struct {
	source   io.ReadCloser
	encoding string
	peeked   []byte // Read from source so far, by conditions.
	sent     int    // How much of peeked the forwarded body has returned.
	err      error  // The error that ended peeking.
}

func newPeekedBody(source io.ReadCloser, header http.Header) *peekedBody {
	if source == nil {
		source = http.NoBody
	}
	return &peekedBody{source: source, encoding: strings.Join(header.Values("Content-Encoding"), ",")}
}

func (b *peekedBody) Read(p []byte) (int, error) {
	if b.sent < len(b.peeked) {
		n := copy(p, b.peeked[b.sent:])
		b.sent += n
		return n, nil
	}
	return b.source.Read(p)
}

func (b *peekedBody) Close() error { return b.source.Close() }

// A peekReader reads the body from its start. As an io.ByteReader it gives
// a decoder no more than it asks for, so what follows a compressed stream
// can be told from its end.
type peekReader struct {
	body   *peekedBody
	offset int
}

func (r *peekReader) Read(p []byte) (int, error) {
	n, err := r.body.peekAt(p, r.offset)
	r.offset += n
	return n, err
}

// peekAt reads from offset, taking more from the source when the peeked
// bytes end there.
func (b *peekedBody) peekAt(p []byte, offset int) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for offset == len(b.peeked) && b.err == nil {
		b.fill(len(p))
	}
	if readable := min(len(b.peeked), maxConditionBody); offset < readable {
		return copy(p, b.peeked[offset:readable]), nil
	}
	return 0, b.err
}

// fill reads up to n more bytes from the source. One byte past the cap
// tells a body that ends there from one that goes on; it is kept, since it
// has to be forwarded.
func (b *peekedBody) fill(n int) {
	start := len(b.peeked)
	n = min(n, maxConditionBody+1-start)
	b.peeked = slices.Grow(b.peeked, n)
	read, err := b.source.Read(b.peeked[start : start+n])
	b.peeked = b.peeked[:start+read]
	switch {
	case len(b.peeked) > maxConditionBody:
		b.err = errBodyTooLarge
	case err != nil:
		b.err = err
	}
}

func (r *peekReader) ReadByte() (byte, error) {
	var p [1]byte
	for {
		n, err := r.Read(p[:])
		if n == 1 {
			return p[0], nil
		}
		if err != nil {
			return 0, err
		}
	}
}

// decoded reads the body as the upstream will after undoing its
// Content-Encoding. The cap counts decoded bytes as well, so a small
// compressed body cannot inflate past it.
func (b *peekedBody) decoded() (io.Reader, *peekReader, error) {
	raw := &peekReader{body: b}
	switch strings.ToLower(strings.TrimSpace(b.encoding)) {
	case "", "identity":
		return raw, raw, nil
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(raw)
		if err != nil {
			return nil, nil, err
		}
		zr.Multistream(false)
		return &cappedReader{reader: zr, left: maxConditionBody}, raw, nil
	}
	return nil, nil, fmt.Errorf("unsupported Content-Encoding %q", b.encoding)
}

type cappedReader struct {
	reader io.Reader
	left   int
}

func (r *cappedReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		// Only a read that returns data shows the stream goes on.
		var one [1]byte
		if n, err := r.reader.Read(one[:]); n == 0 {
			return 0, err
		}
		return 0, errBodyTooLarge
	}
	n, err := r.reader.Read(p[:min(len(p), r.left)])
	r.left -= n
	return n, err
}

// all reads the whole decoded body, which must end where its encoding does.
func (b *peekedBody) all() ([]byte, error) {
	decoded, raw, err := b.decoded()
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(decoded)
	if err != nil {
		return nil, err
	}
	if _, err := raw.ReadByte(); err != io.EOF {
		if err == nil {
			err = errors.New("data after the end of the encoded body")
		}
		return nil, err
	}
	return data, nil
}

// readJSON reads the whole body as one JSON value.
func readJSON(b *peekedBody) (any, error) {
	data, err := b.all()
	if err != nil {
		return nil, err
	}
	return parseStrictJSON(data)
}

// Numbers are doubles, as in most parsers, so a condition compares a body's
// 1 with 1 and gets true.
//
// Parsers disagree on a duplicate key (encoding/json takes the last one,
// and takes keys that differ only in case for one), on invalid UTF-8, and
// on data after the value, so a body with any of them has no reading every
// upstream shares.
func parseStrictJSON(data []byte) (any, error) {
	// Valid also bounds the nesting, so the walk below cannot run deep.
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, errors.New("body is not valid JSON")
	}
	return strictJSONValue(json.NewDecoder(bytes.NewReader(data)))
}

// foldCase maps a string to the one spelling shared by every string that
// differs from it only in case. It is the folding of strings.EqualFold and
// of the keys encoding/json matches, so two keys that decoder takes for one
// have equal folds.
func foldCase(s string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for folded := unicode.SimpleFold(r); folded != r; folded = unicode.SimpleFold(folded) {
			least = min(least, folded)
		}
		return least
	}, s)
}

// A jsonObject is a JSON object as conditions read it. Some decoders match
// a key without regard to case and others exactly, so a key that is absent
// as a condition spells it and present in another case is there for one
// upstream and not for the other. Asking for it is an error, for a presence
// test as well as for a read.
type jsonObject struct {
	traits.Mapper
	fields map[string]any
	folded map[string]bool // The fold of every key.
}

func newJSONObject(fields map[string]any, folded map[string]bool) *jsonObject {
	mapper := types.DefaultTypeAdapter.NativeToValue(fields).(traits.Mapper)
	return &jsonObject{Mapper: mapper, fields: fields, folded: folded}
}

func (o *jsonObject) inAnotherCase(key ref.Val) *types.Err {
	name, ok := key.(types.String)
	if !ok {
		return nil
	}
	if _, exact := o.fields[string(name)]; exact || !o.folded[foldCase(string(name))] {
		return nil
	}
	return types.NewErr("key %q is in the body in another case", string(name)).(*types.Err)
}

func (o *jsonObject) Find(key ref.Val) (ref.Val, bool) {
	if err := o.inAnotherCase(key); err != nil {
		return err, false
	}
	return o.Mapper.Find(key)
}

func (o *jsonObject) Get(key ref.Val) ref.Val {
	if err := o.inAnotherCase(key); err != nil {
		return err
	}
	return o.Mapper.Get(key)
}

func (o *jsonObject) Contains(key ref.Val) ref.Val {
	if err := o.inAnotherCase(key); err != nil {
		return err
	}
	return o.Mapper.Contains(key)
}

func strictJSONValue(dec *json.Decoder) (any, error) {
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		folded := make(map[string]bool)
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return nil, err
			}
			name, _ := key.(string)
			fold := foldCase(name)
			if folded[fold] {
				return nil, fmt.Errorf("duplicate key %q", name)
			}
			folded[fold] = true
			if object[name], err = strictJSONValue(dec); err != nil {
				return nil, err
			}
		}
		_, err := dec.Token()
		return newJSONObject(object, folded), err
	case json.Delim('['):
		list := []any{}
		for dec.More() {
			value, err := strictJSONValue(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, value)
		}
		_, err := dec.Token()
		return list, err
	}
	return token, nil
}

// graphqlQueryOnly says whether a parsed body is one GraphQL request that
// can only read. The document goes through a real parser: a text check
// would miss a mutation after a comment or a fragment.
func graphqlQueryOnly(body any) (bool, error) {
	if _, batch := body.([]any); batch {
		return false, nil
	}
	var query string
	object, ok := body.(*jsonObject)
	if ok {
		query, ok = object.fields["query"].(string)
	}
	if !ok {
		return false, errors.New("body is not a GraphQL request")
	}
	document, err := parser.ParseQuery(&ast.Source{Input: query})
	if err != nil {
		return false, err
	}
	for _, operation := range document.Operations {
		if operation.Operation != ast.Query {
			return false, nil
		}
	}
	return len(document.Operations) > 0, nil
}
