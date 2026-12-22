package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

// chatStreamFixture is a canonical OpenAI Chat SSE stream whose authoritative
// usage is input 10 (inclusive), output 4, total 14, cache read 5, cache write
// 2 and reasoning 2. The finish chunk is followed by a usage-only chunk and the
// [DONE] sentinel.
func chatStreamFixture() string {
	return strings.Join([]string{
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}` + "\n\n",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14,"prompt_tokens_details":{"cached_tokens":5,"cache_write_tokens":2},"completion_tokens_details":{"reasoning_tokens":2}}}` + "\n\n",
		"data: [DONE]\n\n",
	}, "")
}

// splitBytes cuts a payload into small, arithmetically scattered fragments so
// the framer must reassemble lines and events across reads.
func splitBytes(data string, size int) [][]byte {
	var out [][]byte
	for i := 0; i < len(data); i += size {
		end := i + size
		if end > len(data) {
			end = len(data)
		}
		out = append(out, []byte(data[i:end]))
	}
	return out
}

type streamOutcome struct {
	emitted  [][]byte
	closeMsg string
}

// runProviderChatStream drives executeStream over a provider chat request whose
// upstream reads are the supplied fragments.
func runProviderChatStream(t *testing.T, fragments [][]byte) (streamOutcome, error) {
	t.Helper()
	host := &fakeHost{}
	var mu sync.Mutex
	index := 0
	var emitted [][]byte
	closeMsg := ""
	closed := make(chan struct{})
	var closeOnce sync.Once
	host.handler = func(method string, payload []byte) (any, error) {
		switch method {
		case pluginabi.MethodHostHTTPOperationOpen:
			return map[string]string{"operation_id": "op"}, nil
		case pluginabi.MethodHostHTTPDoStream:
			return map[string]any{"status_code": 200, "stream_id": "up-1"}, nil
		case pluginabi.MethodHostHTTPStreamRead:
			mu.Lock()
			if index >= len(fragments) {
				mu.Unlock()
				return map[string]any{"done": true}, nil
			}
			frag := fragments[index]
			index++
			mu.Unlock()
			return map[string]any{"payload": frag}, nil
		case pluginabi.MethodHostStreamEmit:
			var req struct {
				Payload []byte `json:"payload"`
			}
			_ = json.Unmarshal(payload, &req)
			mu.Lock()
			emitted = append(emitted, req.Payload)
			mu.Unlock()
			return map[string]any{}, nil
		case pluginabi.MethodHostStreamClose:
			var req struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(payload, &req)
			mu.Lock()
			closeMsg = req.Error
			mu.Unlock()
			closeOnce.Do(func() { close(closed) })
			return map[string]any{}, nil
		default:
			return nil, nil
		}
	}
	m := host.manager()
	m.setConfig(Config{Mode: ModeProvider, BaseURL: "http://127.0.0.1:9"})

	req := providerExecutorRequest("deepseek/deepseek-v4-flash-fast", "openai", "openai", openAIChatBody)
	req.Stream = true
	req.StreamID = "down-1"
	if err := m.executeStream(req); err != nil {
		return streamOutcome{}, err
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatalf("worker never closed the downstream stream")
	}
	mu.Lock()
	defer mu.Unlock()
	return streamOutcome{emitted: emitted, closeMsg: closeMsg}, nil
}

// TestStreamChatScatteredReadsKeepsTrailingUsageAndTerminal proves the chat
// stream keeps consuming after finish_reason so the trailing usage frame and the
// [DONE] sentinel are not dropped, even when every read is a tiny fragment.
func TestStreamChatScatteredReadsKeepsTrailingUsageAndTerminal(t *testing.T) {
	outcome, err := runProviderChatStream(t, splitBytes(chatStreamFixture(), 5))
	if err != nil {
		t.Fatalf("chat stream must open: %v", err)
	}
	if outcome.closeMsg != "" {
		t.Fatalf("a stream with finish_reason and [DONE] must close cleanly, got %q", outcome.closeMsg)
	}
	var sawFinish, sawUsage bool
	for _, frame := range outcome.emitted {
		if !json.Valid(frame) {
			t.Fatalf("chat passthrough frame must be bare JSON: %q", frame)
		}
		if r := gjson.GetBytes(frame, "choices.0.finish_reason"); r.Exists() && r.String() == "stop" {
			sawFinish = true
		}
		if u := gjson.GetBytes(frame, "usage"); u.IsObject() {
			if u.Get("prompt_tokens").Int() == 10 && u.Get("completion_tokens").Int() == 4 {
				sawUsage = true
			}
		}
	}
	if !sawFinish {
		t.Errorf("finish chunk was not emitted")
	}
	if !sawUsage {
		t.Errorf("trailing usage frame was dropped; emitted %d frames", len(outcome.emitted))
	}
}

// TestStreamChatTerminalWithoutDoneIsSuccess proves an upstream that ends after
// a proven finish_reason (no [DONE]) is not reported as a truncation.
func TestStreamChatTerminalWithoutDoneIsSuccess(t *testing.T) {
	stream := strings.TrimSuffix(chatStreamFixture(), "data: [DONE]\n\n")
	outcome, err := runProviderChatStream(t, splitBytes(stream, 11))
	if err != nil {
		t.Fatalf("chat stream must open: %v", err)
	}
	if outcome.closeMsg != "" {
		t.Fatalf("EOF after a proven finish_reason must not be a truncation, got %q", outcome.closeMsg)
	}
}

// TestStreamChatTruncationFails proves content-only EOF without any terminal is
// surfaced as a truncated stream rather than a clean success.
func TestStreamChatTruncationFails(t *testing.T) {
	stream := `data: {"id":"1","choices":[{"index":0,"delta":{"content":"partial"},"finish_reason":null}]}` + "\n\n"
	outcome, err := runProviderChatStream(t, splitBytes(stream, 7))
	if err != nil {
		t.Fatalf("stream open itself must succeed: %v", err)
	}
	if outcome.closeMsg == "" {
		t.Errorf("an upstream EOF without a terminal must close with an error")
	}
}

// TestPreflightEmptyEOFFails proves an upstream that closes before any frame is
// reported synchronously (the host can fail over) rather than as an empty 200.
func TestPreflightEmptyEOFFails(t *testing.T) {
	_, err := runProviderChatStream(t, nil)
	if err == nil {
		t.Fatalf("empty EOF must fail the RPC synchronously")
	}
	var provErr *ProviderError
	if !errors.As(err, &provErr) || provErr.HTTPStatus != 502 {
		t.Fatalf("empty EOF must be a 502 ProviderError, got %v", err)
	}
}

// TestRestoreCLIControlsRecoversDroppedFields proves the original, validated
// generation controls survive the SDK openai/responses → Claude conversion:
// temperature is restored and the SDK's synthetic max_tokens default is only
// kept when the client really sent a limit.
func TestRestoreCLIControlsRecoversDroppedFields(t *testing.T) {
	original := []byte(`{"model":"commandcode/x","messages":[{"role":"user","content":"hi"}],"temperature":0.25,"max_completion_tokens":256}`)
	anthropic, err := toAnthropic(translator.FormatOpenAI, "native-x", original)
	if err != nil {
		t.Fatalf("toAnthropic failed: %v", err)
	}
	if gjson.GetBytes(anthropic, "temperature").Exists() {
		t.Fatalf("precondition: the SDK conversion was expected to drop temperature")
	}
	restored := restoreCLIControls(translator.FormatOpenAI, anthropic, original)
	if got := gjson.GetBytes(restored, "temperature").Float(); got != 0.25 {
		t.Errorf("temperature = %v, want 0.25", got)
	}
	if got := gjson.GetBytes(restored, "max_tokens").Int(); got != 256 {
		t.Errorf("max_tokens = %d, want 256 (max_completion_tokens wins)", got)
	}

	// A plain max_tokens is honoured too, and an absent limit lets the builder
	// default apply instead of the SDK's invented 32000.
	withMax := []byte(`{"model":"x","messages":[],"max_tokens":77}`)
	restoredMax := restoreCLIControls(translator.FormatOpenAI, []byte(`{"max_tokens":32000}`), withMax)
	if got := gjson.GetBytes(restoredMax, "max_tokens").Int(); got != 77 {
		t.Errorf("max_tokens = %d, want 77", got)
	}
	noLimit := []byte(`{"model":"x","messages":[]}`)
	restoredNone := restoreCLIControls(translator.FormatOpenAI, []byte(`{"max_tokens":32000}`), noLimit)
	if gjson.GetBytes(restoredNone, "max_tokens").Exists() {
		t.Errorf("the SDK's synthetic max_tokens must be deleted so the CLI default applies")
	}
}

// TestRestoreCLIControlsResponsesOutputLimit proves the Responses spelling is
// mapped onto the Anthropic max_tokens field.
func TestRestoreCLIControlsResponsesOutputLimit(t *testing.T) {
	original := []byte(`{"model":"x","input":[],"temperature":0.5,"max_output_tokens":512}`)
	out := restoreCLIControls(translator.FormatOpenAIResponse, []byte(`{"max_tokens":32000}`), original)
	if got := gjson.GetBytes(out, "max_tokens").Int(); got != 512 {
		t.Errorf("max_tokens = %d, want 512", got)
	}
	if got := gjson.GetBytes(out, "temperature").Float(); got != 0.5 {
		t.Errorf("temperature = %v, want 0.5", got)
	}
}

// TestReasoningEffortPrefersMetadataThenBody proves the effort is resolved from
// host metadata first, except explicitly disabled thinking, and otherwise from
// the protocol-specific body field.
func TestReasoningEffortPrefersMetadataThenBody(t *testing.T) {
	openai := []byte(`{"reasoning_effort":"high"}`)
	if got := reasoningEffort(nil, translator.FormatOpenAI, openai); got != "high" {
		t.Errorf("openai body effort = %q, want high", got)
	}
	if got := reasoningEffort(map[string]any{"reasoning_effort": "low"}, translator.FormatOpenAI, openai); got != "low" {
		t.Errorf("metadata effort must win, got %q", got)
	}
	if got := reasoningEffort(nil, translator.FormatOpenAIResponse, []byte(`{"reasoning":{"effort":"medium"}}`)); got != "medium" {
		t.Errorf("responses body effort = %q, want medium", got)
	}
	if got := reasoningEffort(nil, translator.FormatClaude, []byte(`{"output_config":{"effort":"high"}}`)); got != "high" {
		t.Errorf("claude output_config effort = %q, want high", got)
	}
	if got := reasoningEffort(map[string]any{"reasoning_effort": "high"}, translator.FormatClaude, []byte(`{"thinking":{"type":"disabled"}}`)); got != "none" {
		t.Errorf("explicitly disabled thinking must remain disabled, got %q", got)
	}
	if got := reasoningEffort(nil, translator.FormatOpenAI, []byte(`{}`)); got != "" {
		t.Errorf("absent effort = %q, want empty", got)
	}
}

// The selected native effort must reach the builder without being replaced by
// compatibility switches, including when the host supplies the native effort.
func TestPrepareCLIChatThinking(t *testing.T) {
	for _, tc := range []struct {
		name, controls, metadata, want string
	}{
		{"pi max", `"thinking":{"type":"enabled"},"reasoning_effort":"max"`, "", "max"},
		{"disabled", `"thinking":{"type":"disabled"}`, "", "off"},
		{"metadata overrides effort", `"thinking":{"type":"enabled"},"reasoning_effort":"max"`, "high", "high"},
		{"metadata outranks disabled", `"thinking":{"type":"disabled"}`, "max", "max"},
		{"metadata outranks enabled", `"thinking":{"type":"enabled"},"reasoning_effort":"max"`, "off", "off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &plan{
				native: "deepseek/deepseek-v4.1-flash", key: "fake-key",
				clientReq: translator.FormatOpenAI, clientResp: translator.FormatOpenAI,
				facts:    modelFacts{efforts: []string{"off", "high", "max"}},
				original: []byte(`{"model":"commandcode/deepseek/deepseek-v4.1-flash","max_tokens":128000,"messages":[{"role":"user","content":"hi"}],` + tc.controls + `}`),
			}
			metadata := map[string]any{"canonical_session_id": "pi-session"}
			if tc.metadata != "" {
				metadata["reasoning_effort"] = tc.metadata
			}
			req := rpcExecutorRequest{}
			req.AuthID, req.Model, req.Metadata = "fake-auth", modelPrefix+p.native, metadata
			err := p.prepareCLI(req, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := gjson.GetBytes(p.cliBody, "params.reasoning_effort").String(); got != tc.want {
				t.Fatalf("wire effort = %q, want %q", got, tc.want)
			}
			if gjson.GetBytes(p.cliBody, "thinking").Exists() || gjson.GetBytes(p.cliBody, "params.thinking").Exists() {
				t.Fatal("client thinking control leaked into the native wire")
			}
		})
	}
}

// OpenAI Chat and Responses clients have no native cache_control syntax, so CLI
// mode attaches {"type":"ephemeral"} to their translated system prompt blocks
// while leaving Claude client system prompts untouched and omitting unset
// system prompts completely. Temperature keeps its exact raw JSON token.
func TestPrepareCLISystemCachingAndControls(t *testing.T) {
	t.Run("openai chat system gets ephemeral cache_control and raw temperature", func(t *testing.T) {
		p := &plan{
			native: "claude-sonnet-5-5", key: "fake-key",
			clientReq: translator.FormatOpenAI, clientResp: translator.FormatOpenAI,
			original: []byte(`{"model":"commandcode/claude-sonnet-5-5","temperature":1e-9,"messages":[{"role":"system","content":"be terse"},{"role":"user","content":"hi"}]}`),
		}
		req := rpcExecutorRequest{}
		req.AuthID, req.Model, req.Metadata = "fake-auth", modelPrefix+p.native, map[string]any{"canonical_session_id": "s1"}
		if err := p.prepareCLI(req, nil); err != nil {
			t.Fatal(err)
		}
		sys := gjson.GetBytes(p.cliBody, "params.system")
		if !sys.IsArray() || len(sys.Array()) != 1 {
			t.Fatalf("params.system = %s, want single text block", sys.Raw)
		}
		if got := gjson.GetBytes(p.cliBody, "params.system.0.cache_control").Raw; got != `{"type":"ephemeral"}` {
			t.Fatalf("params.system.0.cache_control = %s, want ephemeral", got)
		}
		if got := gjson.GetBytes(p.cliBody, "params.temperature").Raw; got != "1e-9" {
			t.Fatalf("params.temperature raw = %q, want 1e-9", got)
		}
	})

	t.Run("openai responses instructions gets ephemeral cache_control", func(t *testing.T) {
		p := &plan{
			native: "claude-sonnet-5-5", key: "fake-key",
			clientReq: translator.FormatOpenAIResponse, clientResp: translator.FormatOpenAIResponse,
			original: []byte(`{"model":"commandcode/claude-sonnet-5-5","instructions":"follow instructions","input":[{"role":"user","content":"hi"}]}`),
		}
		req := rpcExecutorRequest{}
		req.AuthID, req.Model, req.Metadata = "fake-auth", modelPrefix+p.native, map[string]any{"canonical_session_id": "s2"}
		if err := p.prepareCLI(req, nil); err != nil {
			t.Fatal(err)
		}
		if got := gjson.GetBytes(p.cliBody, "params.system.0.cache_control").Raw; got != `{"type":"ephemeral"}` {
			t.Fatalf("responses params.system.0.cache_control = %s, want ephemeral", got)
		}
	})

	t.Run("omitted system stays omitted", func(t *testing.T) {
		p := &plan{
			native: "claude-sonnet-5-5", key: "fake-key",
			clientReq: translator.FormatOpenAI, clientResp: translator.FormatOpenAI,
			original: []byte(`{"model":"commandcode/claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}]}`),
		}
		req := rpcExecutorRequest{}
		req.AuthID, req.Model, req.Metadata = "fake-auth", modelPrefix+p.native, map[string]any{"canonical_session_id": "s3"}
		if err := p.prepareCLI(req, nil); err != nil {
			t.Fatal(err)
		}
		if gjson.GetBytes(p.cliBody, "params.system").Exists() {
			t.Fatalf("params.system must be omitted when client sent no system: %s", p.cliBody)
		}
	})

	t.Run("claude system stays verbatim without forced cache_control", func(t *testing.T) {
		p := &plan{
			native: "claude-sonnet-5-5", key: "fake-key",
			clientReq: translator.FormatClaude, clientResp: translator.FormatClaude,
			original: []byte(`{"model":"commandcode/claude-sonnet-5-5","system":"plain claude system","messages":[{"role":"user","content":"hi"}]}`),
		}
		req := rpcExecutorRequest{}
		req.AuthID, req.Model, req.Metadata = "fake-auth", modelPrefix+p.native, map[string]any{"canonical_session_id": "s4"}
		if err := p.prepareCLI(req, nil); err != nil {
			t.Fatal(err)
		}
		if got := gjson.GetBytes(p.cliBody, "params.system").Raw; got != `"plain claude system"` {
			t.Fatalf("claude string system = %s, want verbatim string", got)
		}
	})

	t.Run("five or more openai system blocks emit at most one cache_control on last non-empty block", func(t *testing.T) {
		p := &plan{
			native: "claude-sonnet-5-5", key: "fake-key",
			clientReq: translator.FormatOpenAI, clientResp: translator.FormatOpenAI,
			original: []byte(`{
				"model":"commandcode/claude-sonnet-5-5",
				"messages":[
					{"role":"system","content":"sys-1"},
					{"role":"developer","content":"dev-2"},
					{"role":"system","content":"sys-3"},
					{"role":"developer","content":"dev-4"},
					{"role":"system","content":"sys-5"},
					{"role":"developer","content":"dev-6"},
					{"role":"user","content":"hi"}
				]
			}`),
		}
		req := rpcExecutorRequest{}
		req.AuthID, req.Model, req.Metadata = "fake-auth", modelPrefix+p.native, map[string]any{"canonical_session_id": "s5"}
		if err := p.prepareCLI(req, nil); err != nil {
			t.Fatal(err)
		}
		blocks := gjson.GetBytes(p.cliBody, "params.system").Array()
		if len(blocks) < 5 {
			t.Fatalf("expected >=5 translated system blocks, got %d (%s)", len(blocks), gjson.GetBytes(p.cliBody, "params.system").Raw)
		}
		marked := 0
		markedIndex := -1
		for i, block := range blocks {
			if cc := block.Get("cache_control"); cc.Exists() {
				if cc.Raw != `{"type":"ephemeral"}` {
					t.Fatalf("block %d cache_control = %s, want ephemeral", i, cc.Raw)
				}
				marked++
				markedIndex = i
			}
		}
		if marked != 1 || markedIndex != len(blocks)-1 {
			t.Fatalf("marked = %d at index %d (total %d blocks), want exactly 1 on last block", marked, markedIndex, len(blocks))
		}

		// Trailing empty or whitespace-only text blocks must not receive
		// cache_control; marker falls back to the previous non-empty text block.
		withTrailingBlank := attachTranslatedSystemCache([]byte(`{"system":[{"type":"text","text":"a"},{"type":"text","text":"b"},{"type":"text","text":"  \n\t "}]}`))
		if gjson.GetBytes(withTrailingBlank, "system.2.cache_control").Exists() {
			t.Fatalf("whitespace-only trailing system block must not get cache_control: %s", withTrailingBlank)
		}
		if got := gjson.GetBytes(withTrailingBlank, "system.1.cache_control").Raw; got != `{"type":"ephemeral"}` {
			t.Fatalf("last non-empty block cache_control = %s, want ephemeral", got)
		}
		if gjson.GetBytes(withTrailingBlank, "system.0.cache_control").Exists() {
			t.Fatalf("earlier system block must not get cache_control: %s", withTrailingBlank)
		}
		whitespaceStr := attachTranslatedSystemCache([]byte(`{"system":"   \n"}`))
		if gjson.GetBytes(whitespaceStr, "system").Type != gjson.String {
			t.Fatalf("whitespace-only string system must stay untouched: %s", whitespaceStr)
		}
	})
}

func TestManagerSessionDateStableAcrossUTCMidnight(t *testing.T) {
	m := NewManager(nil)
	beforeMidnight := time.Date(2026, 12, 22, 23, 55, 0, 0, time.UTC)
	afterMidnight := time.Date(2026, 12, 23, 0, 5, 0, 0, time.UTC)
	nextWeek := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	first := m.sessionDate("thread-a", beforeMidnight)
	second := m.sessionDate("thread-a", afterMidnight)
	other := m.sessionDate("thread-b", afterMidnight)

	if first.Format("2006-01-02") != "2026-12-22" {
		t.Fatalf("first date = %s", first.Format("2006-01-02"))
	}
	if second.Format("2006-01-02") != "2026-12-22" {
		t.Fatalf("same thread across UTC midnight must keep initial date, got %s", second.Format("2006-01-02"))
	}
	if other.Format("2006-01-02") != "2026-12-23" {
		t.Fatalf("distinct thread must use current UTC date, got %s", other.Format("2006-01-02"))
	}
	expired := m.sessionDate("thread-a", nextWeek)
	if expired.Format("2006-01-02") != "2026-12-30" {
		t.Fatalf("idle thread past TTL must refresh date, got %s", expired.Format("2006-01-02"))
	}
}

// TestUsageProjectionPreservesPresence proves the overlay restores buckets the
// cross-protocol conversion drops, and never invents a bucket the source never
// carried. Fractions and negatives are refused rather than silently rounded.
func TestUsageProjectionPreservesPresence(t *testing.T) {
	chat := []byte(`{"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14,"prompt_tokens_details":{"cached_tokens":5,"cache_write_tokens":2},"completion_tokens_details":{"reasoning_tokens":2}}}`)
	chatSnap := snapshotUsage(translator.FormatOpenAI, chat)

	// Chat → Responses: cache write and reasoning are restored on the ordinary
	// non-stream Responses document.
	responses := []byte(`{"status":"completed","usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":5}}}`)
	got := projectUsageJSON(translator.FormatOpenAIResponse, responses, chatSnap)
	if v := gjson.GetBytes(got, "usage.input_tokens_details.cache_write_tokens").Int(); v != 2 {
		t.Errorf("cache_write_tokens = %d, want 2", v)
	}
	if v := gjson.GetBytes(got, "usage.output_tokens_details.reasoning_tokens").Int(); v != 2 {
		t.Errorf("reasoning_tokens = %d, want 2", v)
	}

	// Claude → Responses: cache write is folded away by the SDK; the overlay
	// restores it and keeps the inclusive input total self-consistent.
	claude := []byte(`{"usage":{"input_tokens":3,"output_tokens":4,"cache_read_input_tokens":5,"cache_creation_input_tokens":2}}`)
	claudeSnap := snapshotUsage(translator.FormatClaude, claude)
	responses2 := []byte(`{"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,"input_tokens_details":{"cached_tokens":5}}}`)
	got2 := projectUsageJSON(translator.FormatOpenAIResponse, responses2, claudeSnap)
	if v := gjson.GetBytes(got2, "usage.input_tokens_details.cache_write_tokens").Int(); v != 2 {
		t.Errorf("claude cache_write_tokens = %d, want 2", v)
	}
	if v := gjson.GetBytes(got2, "usage.input_tokens").Int(); v != 10 {
		t.Errorf("claude inclusive input = %d, want 10", v)
	}

	// A frame without a usage object is never rewritten, so no extra usage event
	// is synthesized after completion.
	delta := []byte(`{"type":"response.output_text.delta","delta":"x"}`)
	if out := projectUsageJSON(translator.FormatOpenAIResponse, delta, chatSnap); !bytes.Equal(out, delta) {
		t.Errorf("a frame without usage must be left byte-identical")
	}

	// Fractional and negative values must not be silently rounded into buckets.
	bad := snapshotUsage(translator.FormatOpenAI, []byte(`{"usage":{"prompt_tokens":10.5,"completion_tokens":-1}}`))
	if bad.input != nil || bad.output != nil {
		t.Errorf("fractional/negative tokens must be rejected, got %+v", bad)
	}
}

// TestUsageProjectorRestoresResponsesTerminalCacheWrite proves the streaming
// path projects the authoritative cache write onto the SDK's response.completed
// event without adding a second usage event.
func TestUsageProjectorRestoresResponsesTerminalCacheWrite(t *testing.T) {
	p := &usageProjector{source: translator.FormatClaude, client: translator.FormatOpenAIResponse}
	p.observe([]byte(`{"type":"message_delta","usage":{"input_tokens":3,"output_tokens":4,"cache_read_input_tokens":5,"cache_creation_input_tokens":2}}`))

	frame := []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":4,\"total_tokens\":14,\"input_tokens_details\":{\"cached_tokens\":5}}}}\n\n")
	out := p.project(frame)
	event, ok := parseCanonicalFrame(out)
	if !ok {
		t.Fatalf("projected frame must remain a parseable SSE frame: %q", out)
	}
	if name := sseEventName([]byte(out)); name != "response.completed" {
		t.Errorf("event name = %q, want response.completed", name)
	}
	if v := gjson.GetBytes(event.Data, "response.usage.input_tokens_details.cache_write_tokens").Int(); v != 2 {
		t.Errorf("response cache_write_tokens = %d, want 2", v)
	}

	// A native passthrough projector (source == client) must be a no-op.
	noop := &usageProjector{source: translator.FormatOpenAI, client: translator.FormatOpenAI}
	noop.observe([]byte(`{"usage":{"prompt_tokens":10}}`))
	if out := noop.project([]byte(`{"choices":[{"finish_reason":"stop"}]}`)); string(out) != `{"choices":[{"finish_reason":"stop"}]}` {
		t.Errorf("native projector must not rewrite frames, got %q", out)
	}
}

// Cache subtraction must never wrap into a negative authoritative input count.
func TestUsageProjectionIntegerBoundaries(t *testing.T) {
	max := int64(math.MaxInt64)
	zero := int64(0)
	s := usageSnapshot{input: &max, cacheRead: &max, cacheWrite: &max}
	if got := s.exclusiveInput(); got != nil {
		t.Fatalf("an overflowing cache partition must not produce input tokens: %d", *got)
	}
	s.cacheWrite = &zero
	if got := s.exclusiveInput(); got == nil || *got != 0 {
		t.Fatalf("an exact partition at MaxInt64 must produce zero uncached input")
	}
	if got := sumTokens(max, 0); got == nil || *got != max {
		t.Fatalf("MaxInt64 must remain an exact supported count")
	}
	if got := sumTokens(max, 1); got != nil {
		t.Fatalf("a derived sum must reject int64 overflow")
	}
	if got := sumTokens(-1, 1); got != nil {
		t.Fatalf("a derived sum must reject negative buckets")
	}
}
