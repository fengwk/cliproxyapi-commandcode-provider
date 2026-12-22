package commandcode

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
)

// Stream bounds protect against malformed or hostile upstream NDJSON. A single
// event line and the total decoded body are both capped.
const (
	maxLineBytes    = 1 << 20  // 1 MiB per NDJSON line
	maxDecodedBytes = 64 << 20 // 64 MiB of decoded stream
)

var (
	errLineTooLong   = errors.New("ndjson line exceeds maximum length")
	errDecodedTooBig = errors.New("decoded stream exceeds maximum size")
)

type limitedReader struct {
	r         io.Reader
	remaining int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		return 0, errDecodedTooBig
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

// Decoder is a bounded NDJSON reader over the current upstream turn. It handles
// gzip/deflate/brotli, CRLF, final lines without a newline and UTF-8 split
// across chunks, and it keeps per-turn cache-write supplements for the finish
// event.
type Decoder struct {
	reader     *bufio.Reader
	closers    []io.Closer
	terminal   bool
	cacheWrite *int64
}

// DecodeResponseBody decompresses a buffered HTTP response body according to
// contentEncoding (identity/gzip/deflate/br) under a strict decoded-size cap.
// Unknown or stacked encodings fail closed.
func DecodeResponseBody(body []byte, contentEncoding string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, encodingError("invalid decode limit")
	}
	encoding := strings.ToLower(strings.TrimSpace(contentEncoding))
	if strings.Contains(encoding, ",") {
		return nil, encodingError("multiple content encodings are not supported")
	}
	if encoding == "" || encoding == "identity" || encoding == "none" {
		if int64(len(body)) > maxBytes {
			return nil, &Error{Code: CodeContentNotDecodable, Message: "response body exceeded the maximum decoded size", HTTPStatus: 502}
		}
		return body, nil
	}
	src, closers, err := wrapDecompressor(bytes.NewReader(body), encoding)
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, c := range closers {
			_ = c.Close()
		}
	}()
	out, errRead := io.ReadAll(&limitedReader{r: src, remaining: maxBytes + 1})
	if errRead != nil {
		if errors.Is(errRead, errDecodedTooBig) {
			return nil, &Error{Code: CodeContentNotDecodable, Message: "response body exceeded the maximum decoded size", HTTPStatus: 502}
		}
		return nil, encodingError("failed to decode compressed response body")
	}
	if int64(len(out)) > maxBytes {
		return nil, &Error{Code: CodeContentNotDecodable, Message: "response body exceeded the maximum decoded size", HTTPStatus: 502}
	}
	return out, nil
}

func wrapDecompressor(reader io.Reader, encoding string) (io.Reader, []io.Closer, error) {
	var (
		src     io.Reader = reader
		closers []io.Closer
	)
	switch encoding {
	case "", "identity", "none":
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(src)
		if err != nil {
			return nil, nil, encodingError("failed to open gzip stream")
		}
		closers = append(closers, zr)
		src = zr
	case "deflate":
		buffered := bufio.NewReader(src)
		header, peekErr := buffered.Peek(2)
		if len(header) == 2 && looksLikeZlib(header) {
			zr, err := zlib.NewReader(buffered)
			if err != nil {
				return nil, nil, encodingError("failed to open zlib stream")
			}
			closers = append(closers, zr)
			src = zr
		} else if peekErr == nil || len(header) > 0 {
			fr := flate.NewReader(buffered)
			closers = append(closers, fr)
			src = fr
		} else {
			return nil, nil, encodingError("failed to open deflate stream")
		}
	case "br":
		// brotli.Reader surfaces corruption lazily on Read and never fails at
		// construction, so it is not registered as a closer and a damaged
		// stream becomes the typed read path error. Its output still rides the
		// single total decoded-size cap shared with the other encodings.
		src = brotli.NewReader(src)
	default:
		return nil, nil, encodingError("unsupported content encoding")
	}
	return src, closers, nil
}

// NewDecoder wraps reader with the decompressor implied by contentEncoding.
// Unknown encodings fail closed instead of assuming identity.
func NewDecoder(reader io.Reader, contentEncoding string) (*Decoder, error) {
	if reader == nil {
		return nil, encodingError("upstream stream is unavailable")
	}
	encoding := strings.ToLower(strings.TrimSpace(contentEncoding))
	if strings.Contains(encoding, ",") {
		return nil, encodingError("multiple content encodings are not supported")
	}

	src, closers, err := wrapDecompressor(reader, encoding)
	if err != nil {
		return nil, err
	}

	d := &Decoder{
		reader:  bufio.NewReaderSize(&limitedReader{r: src, remaining: maxDecodedBytes}, 64*1024),
		closers: closers,
	}
	return d, nil
}

func looksLikeZlib(header []byte) bool {
	if len(header) < 2 {
		return false
	}
	cmf, flg := header[0], header[1]
	return cmf&0x0f == 8 && (uint16(cmf)<<8|uint16(flg))%31 == 0
}

// Next returns the next validated event. Unknown extension events are skipped.
// EOF before a terminal event is a typed truncation error; error and abort
// events return typed errors.
func (d *Decoder) Next() (Event, error) {
	if d.terminal {
		return Event{}, io.EOF
	}
	for {
		line, err := d.readLine()
		if errors.Is(err, io.EOF) {
			d.terminal = true
			return Event{}, truncatedError()
		}
		if err != nil {
			d.terminal = true
			return Event{}, d.mapReadError(err)
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}

		event, terminal, err := d.handleLine(line)
		if err != nil {
			d.terminal = true
			return Event{}, err
		}
		if terminal {
			d.terminal = true
		}
		if event != nil {
			return *event, nil
		}
	}
}

func (d *Decoder) mapReadError(err error) error {
	switch {
	case errors.Is(err, errLineTooLong):
		return &Error{Code: CodeMalformedEvent, Message: "upstream event line exceeded the maximum length", HTTPStatus: 502}
	case errors.Is(err, errDecodedTooBig):
		return &Error{Code: CodeContentNotDecodable, Message: "upstream stream exceeded the maximum decoded size", HTTPStatus: 502}
	default:
		return &Error{Code: CodeStreamError, Message: "upstream stream read failed", HTTPStatus: 502}
	}
}

func (d *Decoder) readLine() ([]byte, error) {
	var buf []byte
	for {
		chunk, err := d.reader.ReadSlice('\n')
		if len(buf)+len(chunk) > maxLineBytes {
			return nil, errLineTooLong
		}
		buf = append(buf, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf) == 0 {
				return nil, io.EOF
			}
			break
		}
		if err != nil {
			return nil, err
		}
		break
	}
	if n := len(buf); n > 0 && buf[n-1] == '\n' {
		buf = buf[:n-1]
	}
	if n := len(buf); n > 0 && buf[n-1] == '\r' {
		buf = buf[:n-1]
	}
	return buf, nil
}

type rawEvent struct {
	Type             string           `json:"type"`
	Text             *string          `json:"text"`
	ToolCallID       *string          `json:"toolCallId"`
	ToolName         *string          `json:"toolName"`
	Input            json.RawMessage  `json:"input"`
	Args             json.RawMessage  `json:"args"`
	ProviderExecuted *bool            `json:"providerExecuted"`
	FinishReason     *string          `json:"finishReason"`
	RawFinishReason  *string          `json:"rawFinishReason"`
	TotalUsage       json.RawMessage  `json:"totalUsage"`
	Error            json.RawMessage  `json:"error"`
	IsRetryable      *bool            `json:"isRetryable"`
	StatusCode       *json.RawMessage `json:"statusCode"`
	CacheWriteTokens *json.RawMessage `json:"cacheWriteTokens"`
	ProviderMetadata json.RawMessage  `json:"providerMetadata"`
}

func (d *Decoder) handleLine(line []byte) (*Event, bool, error) {
	if !utf8.Valid(line) {
		return nil, false, &Error{Code: CodeContentNotDecodable, Message: "upstream event is not valid UTF-8", HTTPStatus: 502}
	}
	var event rawEvent
	if err := json.Unmarshal(line, &event); err != nil {
		return nil, false, malformedEventError()
	}
	switch event.Type {
	case "text-delta":
		if event.Text == nil {
			return nil, false, malformedEventError()
		}
		return &Event{Type: "text", Text: *event.Text}, false, nil
	case "reasoning-start":
		return &Event{Type: "reasoning-start"}, false, nil
	case "reasoning-delta":
		if event.Text == nil {
			return nil, false, malformedEventError()
		}
		return &Event{Type: "reasoning-delta", Text: *event.Text}, false, nil
	case "reasoning-end":
		return &Event{Type: "reasoning-end"}, false, nil
	case "tool-call":
		return d.handleToolCall(event)
	case "tool-result":
		return nil, false, unsupported("upstream tool-result cannot be represented as a client tool call")
	case "provider-metadata":
		if err := d.absorbProviderMetadata(event.ProviderMetadata); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	case "cache-write-tokens":
		if err := d.absorbCacheWrite(event.CacheWriteTokens); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	case "finish":
		return d.handleFinish(event)
	case "error":
		return nil, false, parseErrorEvent(event)
	case "abort":
		return nil, false, abortedError()
	case "":
		return nil, false, malformedEventError()
	default:
		// Unknown extension event: ignored, but the stream still requires a
		// valid terminal event.
		return nil, false, nil
	}
}

func (d *Decoder) handleToolCall(event rawEvent) (*Event, bool, error) {
	if event.ProviderExecuted != nil && *event.ProviderExecuted {
		return nil, false, unsupported("provider-executed tool calls cannot be represented as client tool calls")
	}
	if event.ToolName == nil || *event.ToolName == "" {
		return nil, false, malformedEventError()
	}
	if event.ToolCallID == nil || *event.ToolCallID == "" {
		return nil, false, malformedEventError()
	}
	raw := event.Input
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = event.Args
	}
	input, err := normalizeToolInput(raw)
	if err != nil {
		return nil, false, err
	}
	return &Event{
		Type:      "tool-call",
		ToolID:    *event.ToolCallID,
		ToolName:  *event.ToolName,
		ToolInput: input,
	}, false, nil
}

func (d *Decoder) handleFinish(event rawEvent) (*Event, bool, error) {
	usage, err := normalizeFinishUsage(event.TotalUsage, d.cacheWrite)
	if err != nil {
		return nil, false, err
	}
	raw := ""
	if event.RawFinishReason != nil {
		raw = *event.RawFinishReason
	} else if event.FinishReason != nil {
		raw = *event.FinishReason
	}
	normalized := ""
	if event.FinishReason != nil {
		normalized = *event.FinishReason
	}
	// A pause_turn in either field is a protocol continuation and always wins;
	// otherwise the normalized AI-SDK reason wins, with the provider-specific
	// raw value as the fallback. A missing or unrecognized terminal reason is an
	// explicit error, never silently declared a successful stop.
	var canonical string
	if isPauseReason(normalized) || isPauseReason(raw) {
		canonical = "pause_turn"
	} else {
		mapped, ok := canonicalFinishReason(normalized, raw)
		if !ok {
			return nil, false, terminalUnknownError()
		}
		canonical = mapped
	}
	return &Event{
		Type:            "finish",
		FinishReason:    canonical,
		RawFinishReason: raw,
		Usage:           &usage,
	}, true, nil
}

func canonicalFinishReason(normalized, raw string) (string, bool) {
	for _, candidate := range []string{normalized, raw} {
		if canonical, ok := mapFinishReason(candidate); ok {
			return canonical, true
		}
	}
	return "", false
}

func isPauseReason(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "pause_turn", "pause-turn":
		return true
	default:
		return false
	}
}

func mapFinishReason(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "stop", "end_turn", "end-turn", "stop_sequence", "stop-sequence":
		return "stop", true
	case "tool-calls", "tool_calls", "tool_use", "tool-use", "tool_call", "function_call", "function-call":
		return "tool_calls", true
	case "length", "max_tokens", "max-tokens", "max_output_tokens", "max-output-tokens":
		return "length", true
	case "content-filter", "content_filter":
		return "content_filter", true
	case "pause_turn", "pause-turn":
		return "pause_turn", true
	default:
		return "", false
	}
}

// normalizeToolInput preserves the client's JSON structure. Objects and arrays
// are returned unchanged; a string is decoded exactly once and must contain a
// JSON object or array. Scalars are explicitly unsupported, and single-element
// arrays are never unwrapped into a different schema.
func normalizeToolInput(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, malformedEventError()
	}
	switch trimmed[0] {
	case '{', '[':
		return json.RawMessage(trimmed), nil
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, malformedEventError()
		}
		inner := bytes.TrimSpace([]byte(s))
		if len(inner) == 0 || (inner[0] != '{' && inner[0] != '[') || !json.Valid(inner) {
			return nil, unsupported("tool input string is not a JSON object or array")
		}
		return json.RawMessage(inner), nil
	default:
		return nil, unsupported("tool input must be a JSON object or array")
	}
}

func (d *Decoder) absorbCacheWrite(raw *json.RawMessage) error {
	if raw == nil || !present(raw) {
		return malformedEventError()
	}
	value, err := parseToken(*raw)
	if err != nil {
		return err
	}
	return d.setCacheWrite(value)
}

func (d *Decoder) setCacheWrite(value int64) error {
	if d.cacheWrite != nil && *d.cacheWrite != value {
		return usageConflict("conflicting cache write supplements in one stream")
	}
	stored := value
	d.cacheWrite = &stored
	return nil
}

func (d *Decoder) absorbProviderMetadata(raw json.RawMessage) error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	var meta struct {
		Anthropic *struct {
			Usage *struct {
				CacheCreation *struct {
					Ephemeral1h *json.RawMessage `json:"ephemeral_1h_input_tokens"`
				} `json:"cache_creation"`
			} `json:"usage"`
		} `json:"anthropic"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return malformedEventError()
	}
	if meta.Anthropic == nil || meta.Anthropic.Usage == nil || meta.Anthropic.Usage.CacheCreation == nil {
		return nil
	}
	value := meta.Anthropic.Usage.CacheCreation.Ephemeral1h
	if value == nil || !present(value) {
		return nil
	}
	tokens, err := parseToken(*value)
	if err != nil {
		return err
	}
	return d.setCacheWrite(tokens)
}

func parseErrorEvent(event rawEvent) *Error {
	status := 0
	retryable := false
	if event.IsRetryable != nil {
		retryable = *event.IsRetryable
	}
	if event.StatusCode != nil && present(event.StatusCode) {
		if value, ok := jsonInt64(*event.StatusCode); ok {
			status = int(value)
		}
	}
	if len(event.Error) > 0 && !bytes.Equal(bytes.TrimSpace(event.Error), []byte("null")) {
		var nested struct {
			StatusCode  *json.RawMessage `json:"statusCode"`
			IsRetryable *bool            `json:"isRetryable"`
		}
		if err := json.Unmarshal(event.Error, &nested); err == nil {
			if status == 0 && nested.StatusCode != nil && present(nested.StatusCode) {
				if value, ok := jsonInt64(*nested.StatusCode); ok {
					status = int(value)
				}
			}
			if nested.IsRetryable != nil {
				retryable = *nested.IsRetryable
			}
		}
	}
	return streamError(status, retryable)
}

// Close releases the decompressor. It never closes the host-owned reader and is
// safe to call more than once.
func (d *Decoder) Close() error {
	if d == nil {
		return nil
	}
	var firstErr error
	for _, closer := range d.closers {
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	d.closers = nil
	return firstErr
}
