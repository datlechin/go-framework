package web

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// readBody reads the body by its content type. A body of any other type,
// or one a standard handler reads, has no input and is left for the handler.
func (r *Request) readBody() (map[string]any, error) {
	if r.Body == nil || r.Body == http.NoBody || r.state.route.Standard {
		return nil, nil
	}

	mediaType, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case isJSON(mediaType):
		return r.readJSON()
	case mediaType == "application/x-www-form-urlencoded":
		return r.readForm()
	case mediaType == "multipart/form-data":
		return r.readMultipart(params["boundary"])
	}

	return nil, nil
}

// buffer reads the whole body and leaves it readable again, so a handler can
// still verify a webhook's signature against the raw bytes.
func (r *Request) buffer() ([]byte, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, bodyError(err)
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))

	return raw, nil
}

// PeekBody returns up to the first n bytes of r.Body without consuming them
// from subsequent reads. Peeked bytes are buffered and counted against the
// request's active [Limits] when the body is later read rather than when
// peeked, allowing global middleware (such as [go.laravel.com/middleware.SpoofMethods])
// to inspect the start of a body before routing applies route-specific limits.
//
// PeekBody waits for the bytes at most
// [go.laravel.com/config.Server.BodyTimeout] in all (60 seconds by default), so
// a client sending its body a byte at a time can't hold the request before
// routing.
//
// If r.Body is nil, [http.NoBody], or n is not positive, PeekBody leaves
// r.Body untouched and returns nil, nil.
func (r *Request) PeekBody(n int) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody || n <= 0 {
		return nil, nil
	}

	lb, ok := r.Body.(*limitedBody)
	if !ok {
		lb = newLimitedBody(r.Request, r.state.limits)
		r.Body = lb
	}

	return lb.peek(n)
}

// JSON unmarshals the request body as JSON into a new value of type T (such as
// a struct or slice) while leaving r.Body buffered and readable again. The
// request's input transforms, such as [go.laravel.com/middleware.TrimStrings],
// apply to the body's values first, keyed by dot path: a list's items are
// 0, 1, and so on, and a single value is item 0. It
// returns a 400 [*Error] if the body is empty, unreadable, or malformed JSON,
// a 408 [*Error] if the body stops arriving for
// [go.laravel.com/config.Server.BodyTimeout], and a 413 [*Error] if the body
// exceeds its [Limits] or its JSON keys add up to more than ten times
// [Limits.Body].
func (r *Request) JSON[T any]() (T, error) {
	var dst T
	err := r.JSONInto(&dst)

	return dst, err
}

// JSONInto unmarshals the request body as JSON into dst while leaving r.Body
// buffered and readable again.
func (r *Request) JSONInto(dst any) error {
	if r.Body == nil || r.Body == http.NoBody {
		return &Error{Status: http.StatusBadRequest, Message: "The request body is empty."}
	}
	raw, err := r.buffer()
	if err != nil {
		return err
	}
	if err := checkJSONLimits(raw, -1, maxJSONKeyBytes(r.state.limits.Body)); err != nil {
		return err
	}
	if transforms := r.state.input.transformList(); len(transforms) > 0 {
		if raw, err = transformJSON(raw, transforms); err != nil {
			return err
		}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &Error{Status: http.StatusBadRequest, Message: "The request body must be valid JSON.", Err: err}
	}

	return nil
}

func bodyError(err error) error {
	if _, ok := errors.AsType[*Error](err); ok {
		return err
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return &Error{Status: http.StatusRequestTimeout, Message: "The request body took too long to arrive.", Err: err}
	}

	return &Error{Status: http.StatusBadRequest, Message: "The request body could not be read.", Err: err}
}

func (r *Request) readJSON() (map[string]any, error) {
	raw, err := r.buffer()
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil, err
	}
	if err := checkJSONLimits(raw, r.state.limits.Fields, maxJSONKeyBytes(r.state.limits.Body)); err != nil {
		return nil, err
	}

	var value any
	if err := json.Unmarshal(raw, &value, r.state.input.jsonNumbers()); err != nil {
		return nil, &Error{Status: http.StatusBadRequest, Message: "The request body is not valid JSON.", Err: err}
	}

	// Only an object has fields. An array or a scalar is still valid JSON,
	// and a handler can decode it from the body itself.
	object, _ := value.(map[string]any)
	if object == nil {
		r.state.input.numberText = nil
	}

	return object, nil
}

// jsonKeyBytesMultiplier scales a route's Limits.Body to the cumulative byte
// length of all JSON keys and array indexes (each counted with its parent
// prefix): 20 MiB at the default 2 MiB body limit.
const jsonKeyBytesMultiplier = 10

func maxJSONKeyBytes(bodyLimit int64) int64 {
	if bodyLimit < 0 {
		return -1
	}
	if bodyLimit > math.MaxInt64/jsonKeyBytesMultiplier {
		return math.MaxInt64
	}

	return bodyLimit * jsonKeyBytesMultiplier
}

// checkJSONLimits scans raw before json.Unmarshal allocates, rejecting JSON
// nested deeper than maxInputNesting levels, payloads with more than maxFields
// object members and array elements (when maxFields >= 0), and payloads whose
// cumulative key bytes exceed maxKeyBytes (when maxKeyBytes >= 0).
func checkJSONLimits(raw []byte, maxFields int, maxKeyBytes int64) error {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	fields := 0
	var keyBytes int64
	var nextPrefix int64
	var prefixes []int64
	if maxKeyBytes >= 0 {
		prefixes = make([]int64, 0, maxInputNesting+1)
	}

	for {
		depth := dec.StackDepth()
		var parentKind jsontext.Kind
		var parentLen int64
		if depth > 0 {
			parentKind, parentLen = dec.StackIndex(depth)
		}

		tok, err := dec.ReadToken()
		if err != nil {
			// At the end, or at a syntax error, which json.Unmarshal
			// reports.
			return nil
		}
		if dec.StackDepth() > maxInputNesting {
			return &Error{
				Status:  http.StatusBadRequest,
				Message: fmt.Sprintf("The request body is nested more than %d levels deep.", maxInputNesting),
			}
		}

		kind := tok.Kind()
		if depth > 0 {
			isMember := parentKind == '{' && parentLen%2 == 0 && kind != '}'
			isElement := parentKind == '[' && kind != ']'
			if isMember || isElement {
				if maxFields >= 0 {
					if fields++; fields > maxFields {
						return tooManyFields(maxFields)
					}
				}
				if maxKeyBytes >= 0 {
					var keyLen int64
					if isMember && kind == '"' {
						keyLen = int64(len(tok.String()))
					} else if isElement {
						keyLen = decimalDigits(parentLen)
					}
					parentPrefix := prefixes[len(prefixes)-1]
					keyBytes += parentPrefix + keyLen
					if keyBytes > maxKeyBytes {
						return postTooLarge(fmt.Sprintf("the JSON body's keys add up to more than their %s limit (Limits.Body)", size(maxKeyBytes)))
					}
					nextPrefix = parentPrefix + keyLen + 1
				}
			}
		}

		if maxKeyBytes >= 0 {
			switch kind {
			case '{', '[':
				prefixes = append(prefixes, nextPrefix)
				nextPrefix = 0
			case '}', ']':
				if len(prefixes) > 0 {
					prefixes = prefixes[:len(prefixes)-1]
				}
			}
		}
	}
}

func decimalDigits(n int64) int64 {
	digits := int64(1)
	for n >= 10 {
		n /= 10
		digits++
	}

	return digits
}

// jsonNumbers preserves exact integer precision past 2^53 (int64 and uint64)
// and records the raw JSON token of every number that decodes as float64 so
// binding and validation never lose precision to shortest-round-trip formatting.
func (in *input) jsonNumbers() json.Options {
	return json.WithUnmarshalers(json.UnmarshalFromFunc(func(dec *jsontext.Decoder, value *any) error {
		if dec.PeekKind() != '0' {
			return errors.ErrUnsupported
		}

		raw, err := dec.ReadValue()
		if err != nil {
			return err
		}
		text := string(raw)
		*value, err = parseNumber(text)
		if _, isFloat := (*value).(float64); isFloat && err == nil {
			if path := dec.StackPointer(); path != "" {
				if in.numberText == nil {
					in.numberText = map[jsontext.Pointer]string{}
				}
				in.numberText[path] = text
			}
		}

		return err
	}))
}

// parseNumber decodes a JSON number as an int64 or uint64 when float64 would
// lose its precision past 2^53, and as a float64 otherwise.
func parseNumber(text string) (any, error) {
	if len(text) > 15 && !strings.ContainsAny(text, ".eE") {
		if integer, err := strconv.ParseInt(text, 10, 64); err == nil && (integer > 1<<53 || integer < -1<<53) {
			return integer, nil
		}
		if text[0] != '-' {
			if unsigned, err := strconv.ParseUint(text, 10, 64); err == nil && unsigned > math.MaxInt64 {
				return unsigned, nil
			}
		}
	}

	return strconv.ParseFloat(text, 64)
}

// transformJSON runs transforms on each scalar value in raw, keyed by its dot
// path, and splices only the values they change into the output so untouched
// payloads allocate nothing and untouched numbers keep their exact text.
func transformJSON(raw []byte, transforms []func(string, any) any) ([]byte, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	var parentsBuf [maxInputNesting + 1]int
	parents := parentsBuf[:0]
	var path []byte
	var out []byte
	var copied, prevEnd int64

	for {
		depth := dec.StackDepth()
		var parentKind jsontext.Kind
		var parentLen int64
		if depth > 0 {
			parentKind, parentLen = dec.StackIndex(depth)
		}

		tok, err := dec.ReadToken()
		if err == io.EOF {
			if out == nil {
				return raw, nil
			}
			return append(out, raw[copied:]...), nil
		}
		if err != nil {
			return nil, &Error{Status: http.StatusBadRequest, Message: "The request body must be valid JSON.", Err: err}
		}

		end := dec.InputOffset()
		kind := tok.Kind()

		if kind == '}' || kind == ']' {
			if len(parents) > 0 {
				parents = parents[:len(parents)-1]
			}
			if len(parents) > 0 {
				path = path[:parents[len(parents)-1]]
			} else {
				path = path[:0]
			}
			prevEnd = end
			continue
		}

		if depth > 0 {
			if parentKind == '{' && parentLen%2 == 0 {
				path = path[:parents[len(parents)-1]]
				if len(parents) > 1 {
					path = append(path, '.')
				}
				path = append(path, tok.String()...)
				prevEnd = end
				continue
			}
			if parentKind == '[' {
				path = path[:parents[len(parents)-1]]
				if len(parents) > 1 {
					path = append(path, '.')
				}
				path = strconv.AppendInt(path, parentLen, 10)
			}
		}

		if kind == '{' || kind == '[' {
			parents = append(parents, len(path))
			prevEnd = end
			continue
		}

		start := tokenStart(raw, prevEnd, end)
		prevEnd = end

		value, ok := jsonScalar(tok, raw[start:end])
		if !ok {
			continue
		}

		key := "0"
		if len(parents) > 0 {
			key = string(path)
		}

		changed := applyJSONTransforms(key, value, transforms)
		if changed == value {
			continue
		}

		encoded, err := json.Marshal(changed)
		if err != nil {
			return nil, fmt.Errorf("web: encode transformed JSON value at %q: %w", key, err)
		}
		if out == nil {
			out = make([]byte, 0, len(raw))
		}
		out = append(out, raw[copied:start]...)
		out = append(out, encoded...)
		copied = end
	}
}

func tokenStart(raw []byte, from, to int64) int64 {
	for from < to {
		switch raw[from] {
		case ' ', '\t', '\r', '\n', ':', ',':
			from++
		default:
			return from
		}
	}

	return from
}

func jsonScalar(tok jsontext.Token, rawToken []byte) (any, bool) {
	switch tok.Kind() {
	case '"':
		return tok.String(), true
	case 't', 'f':
		return tok.Bool(), true
	case 'n':
		return nil, true
	case '0':
		if len(rawToken) <= 15 {
			number, err := tok.Float()
			return number, err == nil
		}
		number, err := parseNumber(string(rawToken))
		return number, err == nil
	}

	return nil, false
}

func applyJSONTransforms(key string, value any, transforms []func(string, any) any) any {
	current := value
	for i, transform := range transforms {
		current = transform(key, current)
		if i+1 < len(transforms) {
			switch current.(type) {
			case map[string]any, []any:
				return transformValue(current, key, "", transforms[i+1:], false, nil)
			}
		}
	}

	return current
}

func (r *Request) readForm() (map[string]any, error) {
	raw, err := r.buffer()
	if err != nil {
		return nil, err
	}
	if limit := r.state.limits.Fields; limit >= 0 && bytes.Count(raw, []byte("&")) >= limit {
		return nil, tooManyFields(limit)
	}

	values, err := url.ParseQuery(string(raw))
	if err != nil {
		return nil, &Error{Status: http.StatusBadRequest, Message: "The request body is not a valid form.", Err: err}
	}

	return nest(values), nil
}

func (r *Request) readMultipart(boundary string) (map[string]any, error) {
	if boundary == "" {
		return nil, &Error{Status: http.StatusBadRequest, Message: "The multipart body has no boundary."}
	}

	limits := *r.state.limits
	reader := multipart.NewReader(r.Body, boundary)
	values := url.Values{}
	files := map[jsontext.Pointer][]*Upload{}
	fields, uploads := 0, 0
	var text int64

	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, bodyError(err)
		}

		if part.FileName() == "" {
			if isFileInput(part) {
				// A browser sends a file input left empty as a file
				// without a name, which is no file.
				continue
			}
			if fields++; limits.Fields >= 0 && fields > limits.Fields {
				return nil, tooManyFields(limits.Fields)
			}
			value, err := readField(part, limits.Body, &text)
			if err != nil {
				return nil, err
			}
			values.Add(part.FormName(), value)
			continue
		}

		if uploads++; limits.Files >= 0 && uploads > limits.Files {
			return nil, postTooLarge(fmt.Sprintf("the form uploads more than %s (Limits.Files)", count(limits.Files, "file")))
		}
		path := segments(part.FormName())
		if len(path) == 0 {
			continue
		}
		if len(path) > 1 && path[len(path)-1] == "" {
			path = path[:len(path)-1]
		}
		file, err := r.saveUpload(part)
		if err != nil {
			return nil, err
		}
		key := pointerOf(path)
		files[key] = append(files[key], file)
	}

	r.state.input.files = listed(files)

	return nest(values), nil
}

// readField reads a text field. Text fields are held in memory, so together
// they get the body limit, not the larger one for uploads. read is how much
// text the form's earlier fields had.
func readField(part io.Reader, limit int64, read *int64) (string, error) {
	if limit >= 0 {
		part = io.LimitReader(part, limit-*read+1)
	}
	value, err := io.ReadAll(part)
	if err != nil {
		return "", bodyError(err)
	}
	if *read += int64(len(value)); limit >= 0 && *read > limit {
		return "", postTooLarge(fmt.Sprintf("the form's text fields are larger than their %s limit (Limits.Body)", size(limit)))
	}

	return string(value), nil
}

func pointerOf(segments []string) jsontext.Pointer {
	var ptr jsontext.Pointer
	for _, segment := range segments {
		ptr = ptr.AppendToken(segment)
	}

	return ptr
}

// listed returns files with the uploads at indexed keys, such as
// attachments.0 and attachments.1, moved into their list, attachments, in
// index order, as nest does for text. Inertia sends a list of files this way
// by default. Keys that aren't exactly 0 to n-1 stay as they are, and paths
// that already hold an upload are left separate so shaped marks the conflict.
func listed(files map[jsontext.Pointer][]*Upload) map[jsontext.Pointer][]*Upload {
	counts := map[jsontext.Pointer]int{}
	for key := range files {
		if parent := key.Parent(); parent != "" {
			if _, ok := parseIndex(key.LastToken()); ok {
				counts[parent]++
			}
		}
	}
	lists := slices.SortedFunc(maps.Keys(counts), func(a, b jsontext.Pointer) int {
		return cmp.Or(cmp.Compare(strings.Count(string(a), "/"), strings.Count(string(b), "/")), strings.Compare(string(a), string(b)))
	})
	for _, list := range lists {
		if files[list] != nil {
			continue
		}
		count := counts[list]
		keys := make([]jsontext.Pointer, count)
		for i := range keys {
			keys[i] = list.AppendToken(strconv.Itoa(i))
		}
		if !slices.ContainsFunc(keys, func(key jsontext.Pointer) bool { return files[key] == nil }) {
			for _, key := range keys {
				files[list] = append(files[list], files[key]...)
				delete(files, key)
			}
		}
	}

	return files
}

func isFileInput(part *multipart.Part) bool {
	_, params, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	_, named := params["filename"]

	return named
}

// saveUpload copies an uploaded file to a temporary file, which is removed
// once the response has been sent.
func (r *Request) saveUpload(part *multipart.Part) (*Upload, error) {
	temp, err := os.CreateTemp("", "laravel-upload-*")
	if err != nil {
		return nil, err
	}
	r.OnFinish(func() { os.Remove(temp.Name()) })

	size, err := io.Copy(temp, part)
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, bodyError(err)
	}

	// The client chooses the name, so only its last element is kept.
	name := filepath.Base(strings.ReplaceAll(part.FileName(), `\`, "/"))

	return &Upload{Name: name, Size: size, path: temp.Name()}, nil
}

func tooManyFields(limit int) error {
	return postTooLarge(fmt.Sprintf("the request has more than %s (Limits.Fields)", count(limit, "field")))
}

// postTooLarge returns the 413 for a request over one of its limits: a short
// message for the user, with the limit it broke as context for developers.
func postTooLarge(limit string) error {
	return fmt.Errorf("%s: %w", limit, &Error{Status: http.StatusRequestEntityTooLarge, Message: "The POST data is too large."})
}

func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}

	return strconv.Itoa(n) + " " + noun + "s"
}

// limitedBody enforces the request's body limit as the body is read. It
// reads the limit late, so middleware on the matched route can still raise
// or lower it.
type limitedBody struct {
	body    io.ReadCloser
	limits  *Limits
	read    int64
	form    bool
	err     error
	peeked  []byte
	peekErr error
}

func newLimitedBody(hr *http.Request, limits *Limits) *limitedBody {
	mediaType, _, _ := mime.ParseMediaType(hr.Header.Get("Content-Type"))

	return &limitedBody{body: hr.Body, limits: limits, form: mediaType == "multipart/form-data"}
}

func (b *limitedBody) limit() int64 {
	if b.form {
		return b.limits.Uploads
	}

	return b.limits.Body
}

func (b *limitedBody) peek(n int) ([]byte, error) {
	if b.err != nil {
		if errors.Is(b.err, io.EOF) {
			return nil, nil
		}

		return nil, b.err
	}

	if want := n - len(b.peeked); want > 0 && b.peekErr == nil {
		// Peeking happens before routing, outside any route's timeout, so a
		// client sending a byte at a time can't stretch it out.
		if conn, ok := b.body.(*connBody); ok && conn.timeout > 0 {
			until := time.Now().Add(conn.timeout)
			old := conn.waitUntil(until)
			if !old.IsZero() && old.Before(until) {
				conn.waitUntil(old)
			}
			defer conn.waitUntil(old)
		}
		more, err := io.ReadAll(io.LimitReader(b.body, int64(want)))
		b.peeked = append(b.peeked, more...)
		b.peekErr = err
	}

	return bytes.Clone(b.peeked[:min(len(b.peeked), n)]), b.peekErr
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}

	var n int
	var err error
	if len(b.peeked) > 0 {
		n = copy(p, b.peeked)
		b.peeked = b.peeked[n:]
		if len(b.peeked) == 0 {
			b.peeked = nil
			err = b.peekErr
			b.peekErr = nil
		}
	} else if b.peekErr != nil {
		err = b.peekErr
		b.peekErr = nil
	} else {
		n, err = b.body.Read(p)
	}

	b.read += int64(n)
	if limit := b.limit(); limit >= 0 && b.read > limit {
		// The bytes past the limit are withheld, so a parser that buffers
		// its reads can't finish the body before it sees the error.
		n -= int(min(b.read-limit, int64(n)))
		b.err = postTooLarge(fmt.Sprintf("the request body is larger than its %s limit (Limits.Body or Limits.Uploads)", size(limit)))

		return n, b.err
	}

	if err != nil {
		b.err = err
	}

	return n, err
}

func (b *limitedBody) Close() error {
	return b.body.Close()
}

func size(bytes int64) string {
	switch {
	case bytes >= 1<<20 && bytes%(1<<20) == 0:
		return fmt.Sprintf("%d MB", bytes>>20)
	case bytes >= 1<<10 && bytes%(1<<10) == 0:
		return fmt.Sprintf("%d KB", bytes>>10)
	}

	return fmt.Sprintf("%d bytes", bytes)
}
