package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"

	"github.com/fengwk/cliproxyapi-commandcode-provider/internal/catalogdata"
)

func testManager(mode Mode, manual ...ManualModel) *Manager {
	m := NewManager(nil)
	m.setConfig(Config{Mode: mode, BaseURL: DefaultBaseURL, ManualModels: manual})
	return m
}

func TestPublishedModelsCLIModeIntersection(t *testing.T) {
	m := testManager(ModeCLI)
	models := m.publishedModels(m.config())
	if len(models) != 114 {
		t.Fatalf("cli mode must publish the reviewed 114-model intersection, got %d", len(models))
	}
	byID := map[string]bool{}
	for _, model := range models {
		byID[model.ID] = true
	}
	if !byID["commandcode/claude-sonnet-5"] {
		t.Fatalf("expected reviewed vision model to be published")
	}
	// A CLI-only model that is absent from the public catalog must not leak.
	if byID["commandcode/minimax/minimax-m3-free"] {
		t.Fatalf("cli-only models must not be published by default")
	}
}

func TestPublishedModelsCapabilities(t *testing.T) {
	m := testManager(ModeCLI)
	models := m.publishedModels(m.config())
	for _, model := range models {
		if model.ID != "commandcode/claude-sonnet-5" {
			continue
		}
		if model.Thinking == nil || len(model.Thinking.Levels) == 0 {
			t.Fatalf("reviewed reasoning levels must be published")
		}
		hasImage := false
		for _, modality := range model.SupportedInputModalities {
			if modality == "image" {
				hasImage = true
			}
		}
		if !hasImage {
			t.Fatalf("reviewed vision modality must be published")
		}
		return
	}
	t.Fatalf("claude-sonnet-5 not found")
}

func TestPublishedModelsProviderEmbeddedStale(t *testing.T) {
	m := testManager(ModeProvider)
	models := m.publishedModels(m.config())
	if len(models) != 117 {
		t.Fatalf("provider mode must publish the embedded last-good snapshot, got %d", len(models))
	}
	info := m.catalogInfoForMode(m.config())
	if info.Source != "embedded" || !info.Stale {
		t.Fatalf("unrefreshed provider catalog must be shown stale: %+v", info)
	}
	if info.FetchedAt == "" {
		t.Fatalf("stale snapshot must carry its source date")
	}
}

func TestPublishedModelsWhitelistAndManual(t *testing.T) {
	m := NewManager(nil)
	m.setConfig(Config{Mode: ModeCLI, BaseURL: DefaultBaseURL, Models: []string{"claude-sonnet-5"}})
	models := m.publishedModels(m.config())
	if len(models) != 1 || models[0].ID != "commandcode/claude-sonnet-5" {
		t.Fatalf("whitelist must narrow the published catalog: %+v", models)
	}

	manual := testManager(ModeCLI, ManualModel{ID: "minimax/minimax-m3-free"})
	models = manual.publishedModels(manual.config())
	found := false
	for _, model := range models {
		if model.ID == "commandcode/minimax/minimax-m3-free" {
			found = true
			if !model.UserDefined {
				t.Fatalf("manual models must be marked user-defined")
			}
		}
	}
	if !found {
		t.Fatalf("manual model must be published even when it is cli-only")
	}
}

func TestResolveTargetFormat(t *testing.T) {
	claudeOnly := []string{"/messages"}
	chatOnly := []string{"/chat/completions"}
	chatAndResponses := []string{"/chat/completions", "/responses"}

	cases := []struct {
		name      string
		client    translator.Format
		endpoints []string
		stream    bool
		want      translator.Format
		wantOK    bool
	}{
		{"claude native", translator.FormatClaude, claudeOnly, true, translator.FormatClaude, true},
		{"openai to claude-only", translator.FormatOpenAI, claudeOnly, true, translator.FormatClaude, true},
		{"responses to claude-only", translator.FormatOpenAIResponse, claudeOnly, true, translator.FormatClaude, true},
		{"claude to chat-only", translator.FormatClaude, chatOnly, true, translator.FormatOpenAI, true},
		{"openai native chat", translator.FormatOpenAI, chatOnly, false, translator.FormatOpenAI, true},
		{"responses native responses", translator.FormatOpenAIResponse, chatAndResponses, true, translator.FormatOpenAIResponse, true},
		{"no declared endpoint", translator.FormatOpenAI, nil, true, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := resolveTargetFormat(tc.client, tc.client, tc.endpoints, tc.stream)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("resolveTargetFormat(%s, %v) = (%q, %v), want (%q, %v)", tc.client, tc.endpoints, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestLookupFactsProviderManual(t *testing.T) {
	m := testManager(ModeProvider, ManualModel{ID: "custom-chat", Protocol: "openai", ContextWindow: 4096})
	facts, ok := m.lookupFacts(m.config(), "custom-chat")
	if !ok {
		t.Fatalf("manual provider model must resolve")
	}
	if !endpointDeclared(facts.endpoints, translator.FormatOpenAI) || facts.contextWindow != 4096 {
		t.Fatalf("manual protocol/context must be applied: %+v", facts)
	}
	// A cross-provider model must not resolve.
	if _, ok := m.lookupFacts(m.config(), "gpt-4o"); ok {
		t.Fatalf("unknown models must fail closed")
	}
}

func TestFactsThinkingHonest(t *testing.T) {
	unknown := modelFacts{native: "x"}
	if unknown.thinkingSupport() != nil {
		t.Fatalf("unknown reasoning must not be invented")
	}
	reasoning := modelFacts{native: "x", reasoningSeen: true, reasoning: true}
	if reasoning.thinkingSupport() == nil {
		t.Fatalf("an observed reasoning capability should be published")
	}
	levelled := modelFacts{native: "x", efforts: []string{"low", "high"}}
	support := levelled.thinkingSupport()
	if support == nil || len(support.Levels) != 2 {
		t.Fatalf("observed effort levels must be published: %+v", support)
	}
}

// Effective count is the reviewed 114-model intersection plus explicit manual
// additions; a whitelist still narrows the same published catalog.
func TestCatalogCountReflectsEffectiveModels(t *testing.T) {
	narrowed := NewManager(nil)
	narrowed.setConfig(Config{Mode: ModeCLI, BaseURL: DefaultBaseURL, Models: []string{"claude-sonnet-5"}})
	if info := narrowed.catalogInfoForMode(narrowed.config()); info.Count != 1 {
		t.Fatalf("the catalog count must reflect the whitelist, got %d", info.Count)
	}
	withManual := testManager(ModeCLI, ManualModel{ID: "minimax/minimax-m3-free"})
	if info := withManual.catalogInfoForMode(withManual.config()); info.Count != 115 {
		t.Fatalf("the catalog count must include manual models, got %d", info.Count)
	}
}

func TestRefreshCatalogFailureMarksStaleKeepsLastGood(t *testing.T) {
	host := &fakeHost{}
	healthy := true
	host.handler = func(method string, _ []byte) (any, error) {
		switch method {
		case pluginabi.MethodHostHTTPOperationOpen:
			return map[string]string{"operation_id": "op"}, nil
		case pluginabi.MethodHostHTTPDo:
			if !healthy {
				return nil, errors.New("upstream down")
			}
			return httpOKResult(`{"data":[{"id":"commandcode/alpha","supported_endpoints":["/chat/completions"]}]}`, nil), nil
		default:
			return nil, nil
		}
	}
	m := host.manager()
	m.setConfig(Config{Mode: ModeProvider, BaseURL: "http://127.0.0.1:9"})
	m.refreshCatalog(nil, "")
	if models, info := m.catalogSnapshot(m.config()); info.Source != "live" || info.Stale || len(models) != 1 {
		t.Fatalf("a successful refresh must yield a fresh live snapshot: %+v", info)
	}
	// A later failure must keep the last-good snapshot but flag it stale.
	healthy = false
	m.catalog.mu.Lock()
	m.catalog.lastAttempt = time.Time{}
	m.catalog.mu.Unlock()
	m.refreshCatalog(nil, "")
	models, info := m.catalogSnapshot(m.config())
	if info.Source != "live" || !info.Stale {
		t.Fatalf("a failed refresh must report the last-good snapshot stale: %+v", info)
	}
	if len(models) != 1 {
		t.Fatalf("a failed refresh must not clear the last-good snapshot: %+v", models)
	}
}

func TestCatalogSnapshotBoundToAuthority(t *testing.T) {
	host := &fakeHost{}
	host.handler = func(method string, _ []byte) (any, error) {
		switch method {
		case pluginabi.MethodHostHTTPOperationOpen:
			return map[string]string{"operation_id": "op"}, nil
		case pluginabi.MethodHostHTTPDo:
			return httpOKResult(`{"data":[{"id":"commandcode/alpha","supported_endpoints":["/chat/completions"]}]}`, nil), nil
		default:
			return nil, nil
		}
	}
	m := host.manager()
	m.setConfig(Config{Mode: ModeProvider, BaseURL: "http://127.0.0.1:9"})
	m.refreshCatalog(nil, "")
	if _, info := m.catalogSnapshot(m.config()); info.Source != "live" {
		t.Fatalf("expected a live snapshot for the first authority: %+v", info)
	}
	// Switching authority must not reuse the old snapshot's endpoints.
	m.setConfig(Config{Mode: ModeProvider, BaseURL: "http://127.0.0.1:8"})
	if _, info := m.catalogSnapshot(m.config()); info.Source != "embedded" || !info.Stale {
		t.Fatalf("a snapshot bound to the old authority must not be reused: %+v", info)
	}
}

func TestInFlightRefreshDiscardedOnAuthorityChange(t *testing.T) {
	host := &fakeHost{}
	var m *Manager
	host.handler = func(method string, _ []byte) (any, error) {
		switch method {
		case pluginabi.MethodHostHTTPOperationOpen:
			return map[string]string{"operation_id": "op"}, nil
		case pluginabi.MethodHostHTTPDo:
			// The authority changes while the refresh is in flight.
			m.setConfig(Config{Mode: ModeProvider, BaseURL: "http://127.0.0.1:8"})
			return httpOKResult(`{"data":[{"id":"commandcode/alpha","supported_endpoints":["/chat/completions"]}]}`, nil), nil
		default:
			return nil, nil
		}
	}
	m = host.manager()
	m.setConfig(Config{Mode: ModeProvider, BaseURL: "http://127.0.0.1:9"})
	m.refreshCatalog(nil, "")

	m.catalog.mu.Lock()
	live := m.catalog.live
	m.catalog.mu.Unlock()
	if live != nil {
		t.Fatalf("a refresh that spanned an authority change must be discarded")
	}
	if _, info := m.catalogSnapshot(m.config()); info.Source != "embedded" {
		t.Fatalf("the new authority must fall back to embedded: %+v", info)
	}
}

func TestNonChatCatalogEntriesNotPublishedOrRoutable(t *testing.T) {
	body := `{"data":[` +
		`{"id":"commandcode/system-only","supported_endpoints":["/system/decide"]},` +
		`{"id":"commandcode/chat-only","supported_endpoints":["/chat/completions"]}]}`
	m := newManagerWithHTTP(body, nil)
	m.refreshCatalog(nil, "")
	models := m.publishedModels(m.config())
	for _, model := range models {
		if strings.HasSuffix(model.ID, "system-only") {
			t.Fatalf("a non-chat endpoint must not be published: %+v", model)
		}
	}
	foundChat := false
	for _, model := range models {
		if strings.HasSuffix(model.ID, "chat-only") {
			foundChat = true
		}
	}
	if !foundChat {
		t.Fatalf("a chat-capable entry must be published: %+v", models)
	}
	if _, ok := m.lookupFacts(m.config(), "system-only"); ok {
		t.Fatalf("a non-chat entry must not be routable")
	}
}

func TestManualModelEligibilityMatchesLookup(t *testing.T) {
	// A provider-only modality is valid metadata but cannot be routed by CLI.
	cli := testManager(ModeCLI, ManualModel{ID: "media-model", InputModalities: []string{"audio"}})
	models := cli.publishedModels(cli.config())
	for _, model := range models {
		if model.ID == "commandcode/media-model" {
			t.Fatalf("cli must not publish a non text/image manual model")
		}
	}
	if _, ok := cli.lookupFacts(cli.config(), "media-model"); ok {
		t.Fatalf("cli lookup must reject the same manual model")
	}
	// Provider routing requires a proven endpoint and can use the broader modality.
	provider := testManager(ModeProvider, ManualModel{ID: "media-model", Protocol: "openai", InputModalities: []string{"audio"}})
	if _, ok := provider.lookupFacts(provider.config(), "media-model"); !ok {
		t.Fatalf("provider lookup must accept a declared endpoint")
	}
	found := false
	for _, model := range provider.publishedModels(provider.config()) {
		if model.ID == "commandcode/media-model" {
			found = true
		}
	}
	if !found {
		t.Fatalf("provider publication must match lookup")
	}
	// A manual model with neither protocol nor catalog endpoint is not selectable.
	undeclared := testManager(ModeProvider, ManualModel{ID: "no-endpoint"})
	for _, model := range undeclared.publishedModels(undeclared.config()) {
		if model.ID == "commandcode/no-endpoint" {
			t.Fatalf("an unproven provider endpoint must stay hidden")
		}
	}
	if _, ok := undeclared.lookupFacts(undeclared.config(), "no-endpoint"); ok {
		t.Fatalf("lookup must hide the same unproven endpoint")
	}
}

func TestAuthModeDoesNotMutateSharedConfig(t *testing.T) {
	m := testManager(ModeCLI)
	request, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"mode": "provider"},
	})
	raw, err := m.handleModelsForAuth(request)
	if err != nil {
		t.Fatalf("model discovery must answer: %v", err)
	}
	env := decodeEnvelope(t, raw)
	if !env.OK {
		t.Fatalf("provider auth discovery must succeed: %+v", env.Error)
	}
	var response pluginapi.ModelResponse
	if err := json.Unmarshal(env.Result, &response); err != nil {
		t.Fatalf("model response must decode: %v", err)
	}
	if len(response.Models) == 0 {
		t.Fatalf("provider auth must publish a catalog even when the plugin default is cli")
	}
	if m.config().Mode != ModeCLI {
		t.Fatalf("discovery must not change the shared default mode")
	}
	// A second credential with an illegal mode must fail without changing the first result's source.
	bad, _ := json.Marshal(map[string]any{"metadata": map[string]any{"mode": "auto"}})
	raw, err = m.handleModelsForAuth(bad)
	if err != nil {
		t.Fatalf("invalid discovery must still return an envelope: %v", err)
	}
	env = decodeEnvelope(t, raw)
	if env.OK || env.Error == nil || env.Error.Code != "invalid_auth_mode" {
		t.Fatalf("illegal auth mode must fail closed: %+v", env.Error)
	}
	if m.config().Mode != ModeCLI {
		t.Fatalf("a failed resolution must not change the shared mode")
	}
}

func TestProviderAuthDiscoversProviderOnlyModel(t *testing.T) {
	// The plugin default stays CLI. Provider auth must still refresh and publish
	// a model that exists only in the provider catalog.
	host := &fakeHost{}
	host.handler = func(method string, payload []byte) (any, error) {
		if strings.Contains(string(payload), "sk-") {
			t.Fatalf("anonymous catalog refresh must not carry a credential")
		}
		switch method {
		case pluginabi.MethodHostHTTPOperationOpen:
			return map[string]string{"operation_id": "op-1"}, nil
		case pluginabi.MethodHostHTTPDo:
			return httpOKResult(`{"data":[{"id":"provider-only-model","supported_endpoints":["/messages"]}]}`, nil), nil
		default:
			return nil, nil
		}
	}
	m := host.manager()
	m.setConfig(Config{Mode: ModeCLI, BaseURL: "http://127.0.0.1:9"})
	request, _ := json.Marshal(map[string]any{
		"metadata":         map[string]any{"mode": "provider"},
		"host_callback_id": "cb-1",
	})
	raw, err := m.handleModelsForAuth(request)
	if err != nil {
		t.Fatalf("provider discovery must answer: %v", err)
	}
	env := decodeEnvelope(t, raw)
	if !env.OK {
		t.Fatalf("provider discovery must succeed: %+v", env.Error)
	}
	var response pluginapi.ModelResponse
	if err := json.Unmarshal(env.Result, &response); err != nil {
		t.Fatalf("model response must decode: %v", err)
	}
	found := false
	for _, model := range response.Models {
		if model.ID == "commandcode/provider-only-model" {
			found = true
		}
		if model.ID == "commandcode/minimax/minimax-m3-free" {
			t.Fatalf("a cli-only model must not be published for provider auth")
		}
	}
	if !found {
		t.Fatalf("provider-only model must be published for provider auth")
	}
	if !host.called(pluginabi.MethodHostHTTPDo) {
		t.Fatalf("provider auth must refresh the anonymous catalog")
	}
	if m.config().Mode != ModeCLI {
		t.Fatalf("provider discovery must not change the shared cli default")
	}
}

func TestCatalogEligibilityStaysWithCurrentSnapshot(t *testing.T) {
	// A live provider snapshot replaces the embedded catalog. An embedded-only
	// model must not become routable through a manual entry that has no protocol.
	host := &fakeHost{}
	host.handler = func(method string, _ []byte) (any, error) {
		switch method {
		case pluginabi.MethodHostHTTPOperationOpen:
			return map[string]string{"operation_id": "op-1"}, nil
		case pluginabi.MethodHostHTTPDo:
			return httpOKResult(`{"data":[{"id":"live-chat","supported_endpoints":["/chat/completions"]},{"id":"decision-only","supported_endpoints":["/system/decide"]}]}`, nil), nil
		default:
			return nil, nil
		}
	}
	m := host.manager()
	m.setConfig(Config{
		Mode:         ModeProvider,
		BaseURL:      "http://127.0.0.1:9",
		ManualModels: []ManualModel{{ID: "claude-sonnet-5"}, {ID: "decision-only"}},
	})
	m.refreshCatalog(nil, "")
	models := m.publishedModels(m.config())
	for _, model := range models {
		if strings.HasSuffix(model.ID, "claude-sonnet-5") || strings.HasSuffix(model.ID, "decision-only") {
			t.Fatalf("live catalog must not revive an omitted or decision-only model: %+v", model)
		}
	}
	if _, ok := m.lookupFacts(m.config(), "claude-sonnet-5"); ok {
		t.Fatalf("lookup must not use the embedded catalog behind a live snapshot")
	}
	if _, ok := m.lookupFacts(m.config(), "decision-only"); ok {
		t.Fatalf("a decision-only endpoint must not count as a provider endpoint")
	}
	if _, ok := m.lookupFacts(m.config(), "live-chat"); !ok {
		t.Fatalf("the current live chat model must remain routable")
	}
	cliOnly := testManager(ModeCLI)
	if _, ok := cliOnly.lookupFacts(cliOnly.config(), "minimax/minimax-m3-free"); ok {
		t.Fatalf("a cli-only model must not execute without an explicit manual entry")
	}
	explicit := testManager(ModeCLI, ManualModel{ID: "minimax/minimax-m3-free"})
	if _, ok := explicit.lookupFacts(explicit.config(), "minimax/minimax-m3-free"); !ok {
		t.Fatalf("an explicit cli-only manual model must remain routable")
	}
}

func TestDecodePublicCatalogBounds(t *testing.T) {
	if _, err := decodePublicCatalog([]byte(`{"data":[{"id":"x","context_length":-1,"supported_endpoints":["/chat/completions"]}]}`)); err == nil {
		t.Fatalf("a negative context length must be rejected")
	}
	if _, err := decodePublicCatalog([]byte(`{"data":[{"id":"","supported_endpoints":["/chat/completions"]}]}`)); err == nil {
		t.Fatalf("an empty id must be rejected")
	}
	if _, err := decodePublicCatalog([]byte(`{"data":[{"id":"a b","supported_endpoints":["/chat/completions"]}]}`)); err == nil {
		t.Fatalf("an id with whitespace must be rejected")
	}
	entries := make([]string, 0, maxCatalogEntries+1)
	for i := 0; i <= maxCatalogEntries; i++ {
		entries = append(entries, `{"id":"m`+strconv.Itoa(i)+`","supported_endpoints":["/chat/completions"]}`)
	}
	if _, err := decodePublicCatalog([]byte(`{"data":[` + strings.Join(entries, ",") + `]}`)); err == nil {
		t.Fatalf("a catalog larger than %d entries must be rejected", maxCatalogEntries)
	}
	// Unknown capability fields are ignored, never guessed into reasoning facts.
	models, err := decodePublicCatalog([]byte(`{"data":[{"id":"commandcode/x","context_length":7,"reasoning":true,"unknown":"y","supported_endpoints":["/chat/completions"]}]}`))
	if err != nil || len(models) != 1 || models[0].ContextLength != 7 {
		t.Fatalf("unknown fields must be ignored: %v %+v", err, models)
	}
}

func compressBrotli(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := brotli.NewWriter(&buf)
	if _, err := w.Write(raw); err != nil {
		t.Fatalf("brotli write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("brotli close: %v", err)
	}
	return buf.Bytes()
}

func TestRefreshCLICatalogLiveBrotliAnd304(t *testing.T) {
	liveJSON := []byte(`{
	  "object":"list",
	  "schemaVersion":1,
	  "catalogVersion":"live-sha-v2",
	  "refreshAfterSeconds":300,
	  "data":[
	    {"id":"brand-new/cli-model","name":"Brand New CLI","context_length":262144,"maxOutputTokens":32768,"inputModalities":["text","image"],"reasoningEfforts":["low","high"],"hidden":false},
	    {"id":"retired/hidden-model","name":"Hidden CLI","context_length":131072,"maxOutputTokens":8192,"inputModalities":["text"],"reasoningEfforts":["medium"],"hidden":true},
	    {"id":"audio/only-model","name":"Audio Only","context_length":4096,"maxOutputTokens":1024,"inputModalities":["audio"],"hidden":false}
	  ]
	}`)
	var seenETags []string
	var seenURLs []string
	var callCount int
	host := &fakeHost{}
	host.handler = func(method string, payload []byte) (any, error) {
		switch method {
		case pluginabi.MethodHostHTTPOperationOpen:
			return map[string]string{"operation_id": "op-cli"}, nil
		case pluginabi.MethodHostHTTPDo:
			var req HTTPDoRequest
			if err := json.Unmarshal(payload, &req); err != nil {
				t.Fatalf("decode HTTPDoRequest: %v", err)
			}
			if req.Headers.Get("Authorization") != "" {
				t.Fatalf("client catalog fetch must be anonymous")
			}
			if req.Headers.Get("user-agent") != "node" || req.Headers.Get("accept") != "application/json" {
				t.Fatalf("unexpected client catalog headers: %+v", req.Headers)
			}
			if req.WireProfile == nil || !req.WireProfile.HTTP1Only || !req.WireProfile.DisableAutoCompression {
				t.Fatalf("missing CLI wire profile on client catalog fetch: %+v", req.WireProfile)
			}
			seenURLs = append(seenURLs, req.URL)
			seenETags = append(seenETags, req.Headers.Get("if-none-match"))
			callCount++
			if callCount == 1 {
				return pluginapi.HTTPResponse{
					StatusCode: http.StatusOK,
					Headers:    http.Header{"Content-Encoding": []string{"br"}},
					Body:       compressBrotli(t, liveJSON),
				}, nil
			}
			return pluginapi.HTTPResponse{StatusCode: http.StatusNotModified}, nil
		default:
			return nil, nil
		}
	}

	m := host.manager()
	m.setConfig(Config{
		Mode:         ModeCLI,
		BaseURL:      "http://127.0.0.1:9",
		ManualModels: []ManualModel{{ID: "retired/hidden-model"}},
	})
	m.refreshCLICatalog(nil, "")

	if len(seenURLs) != 1 || !strings.HasSuffix(seenURLs[0], endpointClientModels) {
		t.Fatalf("expected GET %s, got %v", endpointClientModels, seenURLs)
	}
	if seenETags[0] != `"`+catalogdata.ClientCatalogVersion+`"` {
		t.Fatalf("initial if-none-match = %q, want %q", seenETags[0], `"`+catalogdata.ClientCatalogVersion+`"`)
	}

	info := m.catalogInfoForMode(m.config())
	if info.Source != "live" || info.Stale || info.Count != 2 {
		t.Fatalf("expected live fresh CLI catalog with 2 models (1 visible + 1 manual hidden), got %+v", info)
	}
	models := m.publishedModels(m.config())
	byID := map[string]pluginapi.ModelInfo{}
	for _, model := range models {
		byID[model.ID] = model
	}
	if got, ok := byID["commandcode/brand-new/cli-model"]; !ok || got.MaxCompletionTokens != 32768 || got.Thinking == nil || len(got.Thinking.Levels) != 2 {
		t.Fatalf("brand-new live CLI model capabilities wrong: %+v", got)
	}
	if got, ok := byID["commandcode/retired/hidden-model"]; !ok || !got.UserDefined || got.MaxCompletionTokens != 8192 {
		t.Fatalf("manual hidden model must inherit live capabilities: %+v", got)
	}
	if _, ok := byID["commandcode/audio/only-model"]; ok {
		t.Fatalf("audio-only model must not be published in CLI mode")
	}
	if _, ok := m.lookupFacts(m.config(), "brand-new/cli-model"); !ok {
		t.Fatalf("live visible CLI model must be routable")
	}
	if _, ok := m.lookupFacts(m.config(), "claude-sonnet-5"); ok {
		t.Fatalf("embedded-only model absent from live view=client must not be routable")
	}

	// Second refresh sends the new catalogVersion ETag and handles 304 Not Modified.
	m.cliCatalog.mu.Lock()
	m.cliCatalog.lastAttempt = time.Time{}
	m.cliCatalog.mu.Unlock()
	m.refreshCLICatalog(nil, "")
	if len(seenETags) != 2 || seenETags[1] != `"live-sha-v2"` {
		t.Fatalf("second if-none-match = %v, want live-sha-v2", seenETags)
	}
	info2 := m.catalogInfoForMode(m.config())
	if info2.Source != "live" || info2.Stale || info2.Count != 2 {
		t.Fatalf("304 must preserve fresh live catalog: %+v", info2)
	}
}

func TestRefreshCLICatalogInitial304RevalidatesEmbedded(t *testing.T) {
	host := &fakeHost{}
	host.handler = func(method string, _ []byte) (any, error) {
		switch method {
		case pluginabi.MethodHostHTTPOperationOpen:
			return map[string]string{"operation_id": "op"}, nil
		case pluginabi.MethodHostHTTPDo:
			return pluginapi.HTTPResponse{StatusCode: http.StatusNotModified}, nil
		default:
			return nil, nil
		}
	}
	m := host.manager()
	m.setConfig(Config{Mode: ModeCLI, BaseURL: "http://127.0.0.1:9"})
	if info := m.catalogInfoForMode(m.config()); info.Source != "embedded" || !info.Stale {
		t.Fatalf("unrefreshed CLI catalog must start embedded+stale: %+v", info)
	}
	m.refreshCLICatalog(nil, "")
	info := m.catalogInfoForMode(m.config())
	if info.Source != "embedded" || info.Stale || info.Count != 114 {
		t.Fatalf("304 on embedded version must mark embedded catalog fresh: %+v", info)
	}
}

func TestRefreshCLICatalogFailureAndAuthorityChange(t *testing.T) {
	healthy := true
	host := &fakeHost{}
	host.handler = func(method string, _ []byte) (any, error) {
		switch method {
		case pluginabi.MethodHostHTTPOperationOpen:
			return map[string]string{"operation_id": "op"}, nil
		case pluginabi.MethodHostHTTPDo:
			if !healthy {
				return nil, errors.New("upstream down")
			}
			return httpOKResult(`{"schemaVersion":1,"catalogVersion":"v1","refreshAfterSeconds":60,"data":[{"id":"live/one","name":"One","context_length":8192,"inputModalities":["text"]}]}`, nil), nil
		default:
			return nil, nil
		}
	}
	m := host.manager()
	m.setConfig(Config{Mode: ModeCLI, BaseURL: "http://127.0.0.1:9"})
	m.refreshCLICatalog(nil, "")
	if info := m.catalogInfoForMode(m.config()); info.Source != "live" || info.Stale || info.Count != 1 {
		t.Fatalf("expected fresh live snapshot: %+v", info)
	}

	healthy = false
	m.cliCatalog.mu.Lock()
	m.cliCatalog.lastAttempt = time.Time{}
	m.cliCatalog.mu.Unlock()
	m.refreshCLICatalog(nil, "")
	if info := m.catalogInfoForMode(m.config()); info.Source != "live" || !info.Stale || info.Count != 1 {
		t.Fatalf("failed refresh must preserve last-good live snapshot marked stale: %+v", info)
	}

	// Switching authority must drop binding to the old snapshot.
	m.setConfig(Config{Mode: ModeCLI, BaseURL: "http://127.0.0.1:8"})
	if info := m.catalogInfoForMode(m.config()); info.Source != "embedded" || !info.Stale {
		t.Fatalf("authority change must fall back to embedded stale: %+v", info)
	}
}

func TestProviderModeEnrichesCapabilitiesFromLiveCLICatalog(t *testing.T) {
	host := &fakeHost{}
	host.handler = func(method string, payload []byte) (any, error) {
		switch method {
		case pluginabi.MethodHostHTTPOperationOpen:
			return map[string]string{"operation_id": "op"}, nil
		case pluginabi.MethodHostHTTPDo:
			var req HTTPDoRequest
			_ = json.Unmarshal(payload, &req)
			if strings.Contains(req.URL, "view=client") {
				return httpOKResult(`{"schemaVersion":1,"catalogVersion":"v-live","refreshAfterSeconds":60,"data":[{"id":"future/model-x","name":"Future X","context_length":500000,"maxOutputTokens":65536,"inputModalities":["text","image"],"reasoningEfforts":["low","max"]}]}`, nil), nil
			}
			return httpOKResult(`{"data":[{"id":"commandcode/future/model-x","name":"Future X","context_length":500000,"supported_endpoints":["/messages"]}]}`, nil), nil
		default:
			return nil, nil
		}
	}
	m := host.manager()
	m.setConfig(Config{Mode: ModeCLI, BaseURL: "http://127.0.0.1:9"})
	m.refreshCLICatalog(nil, "")
	m.refreshCatalog(nil, "")

	provCfg := m.config()
	provCfg.Mode = ModeProvider
	models := m.publishedModels(provCfg)
	if len(models) != 1 || models[0].ID != "commandcode/future/model-x" {
		t.Fatalf("provider models = %+v", models)
	}
	if models[0].MaxCompletionTokens != 65536 || models[0].Thinking == nil || len(models[0].Thinking.Levels) != 2 {
		t.Fatalf("provider mode must enrich capabilities from live client catalog: %+v", models[0])
	}
	if facts, ok := m.lookupFacts(provCfg, "future/model-x"); !ok || !facts.visionEnabled() || facts.maxOutput != 65536 {
		t.Fatalf("lookupFacts must mirror enriched capabilities: ok=%v %+v", ok, facts)
	}
}

func TestDecodeClientCatalogBounds(t *testing.T) {
	badCases := []string{
		`{"schemaVersion":2,"catalogVersion":"v1","data":[{"id":"x","context_length":1}]}`,
		`{"schemaVersion":1,"catalogVersion":"","data":[{"id":"x","context_length":1}]}`,
		`{"schemaVersion":1,"catalogVersion":"v1","data":[]}`,
		`{"schemaVersion":1,"catalogVersion":"v1","data":[{"id":"","context_length":1}]}`,
		`{"schemaVersion":1,"catalogVersion":"v1","data":[{"id":"x","context_length":-1}]}`,
		`{"schemaVersion":1,"catalogVersion":"v1","data":[{"id":"x","context_length":1,"maxOutputTokens":-5}]}`,
	}
	for _, body := range badCases {
		if _, _, _, err := decodeClientCatalog([]byte(body)); err == nil {
			t.Fatalf("invalid client catalog must be rejected: %s", body)
		}
	}
}
