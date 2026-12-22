package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Only CPA metadata supplies the canonical identity; never infer it from body.
func TestCanonicalSessionIDReadsMetadata(t *testing.T) {
	if got := canonicalSessionID(map[string]any{"canonical_session_id": "  abc  "}); got != "abc" {
		t.Fatalf("canonical session must be trimmed: %q", got)
	}
	if got := canonicalSessionID(map[string]any{"canonical_session_id": 5}); got != "" {
		t.Fatalf("non-string canonical session must be ignored")
	}
	if got := canonicalSessionID(nil); got != "" {
		t.Fatalf("nil metadata must yield an empty session")
	}
	if got := derivedSessionID(map[string]any{"derived_session_id": "  ctx:v1:abc  "}); got != "ctx:v1:abc" {
		t.Fatalf("derived session must be trimmed: %q", got)
	}
}

func TestInterceptBeforeAuthAdaptsOnlyOwnModels(t *testing.T) {
	headers := http.Header{}
	headers.Set(sessionHeader, "abc")

	adapted := interceptBeforeAuth(interceptRequest{Model: modelPrefix + "claude-sonnet-5", Headers: headers})
	if len(adapted["X-Session-Affinity"]) != 1 || adapted["X-Session-Affinity"][0] != "abc" {
		t.Fatalf("commandcode model with explicit session must gain affinity: %+v", adapted)
	}

	// Official CommandCode-Session-Id takes precedence over x-commandcode-session.
	both := http.Header{}
	both.Set(sessionHeader, "legacy")
	both.Set(providerSessionHeader, "official-conv-1")
	adapted = interceptBeforeAuth(interceptRequest{Model: modelPrefix + "claude-sonnet-5", Headers: both})
	if len(adapted["X-Session-Affinity"]) != 1 || adapted["X-Session-Affinity"][0] != "official-conv-1" {
		t.Fatalf("CommandCode-Session-Id must take priority: %+v", adapted)
	}

	// Other official agent headers not natively parsed by CPA are also adapted.
	for _, name := range []string{"commandcode-session-id", "x-deepseek-harness-session-id", "agent-session-id"} {
		h := http.Header{name: []string{"agent-sess-42"}}
		got := interceptBeforeAuth(interceptRequest{Model: modelPrefix + "claude-sonnet-5", Headers: h})
		if len(got["X-Session-Affinity"]) != 1 || got["X-Session-Affinity"][0] != "agent-sess-42" {
			t.Fatalf("%s must adapt into X-Session-Affinity: %+v", name, got)
		}
	}

	// Control characters and overlong values must be rejected rather than forwarded.
	for name, bad := range map[string]string{
		"crlf":     "abc\r\nX-Injected: 1",
		"nonascii": "会话-1",
		"overlong": strings.Repeat("a", maxExplicitSessionLen+1),
	} {
		h := http.Header{}
		h.Set(providerSessionHeader, bad)
		if got := interceptBeforeAuth(interceptRequest{Model: modelPrefix + "claude-sonnet-5", Headers: h}); got != nil {
			t.Fatalf("invalid explicit session (%s) must be ignored: %+v", name, got)
		}
	}

	if got := interceptBeforeAuth(interceptRequest{Model: "other/model", Headers: headers}); got != nil {
		t.Fatalf("foreign models must not be rewritten: %+v", got)
	}

	existing := http.Header{}
	existing.Set(sessionHeader, "abc")
	existing.Set(providerSessionHeader, "official")
	existing.Set("X-Session-Affinity", "keep")
	if got := interceptBeforeAuth(interceptRequest{Model: modelPrefix + "claude-sonnet-5", Headers: existing}); got != nil {
		t.Fatalf("an existing affinity header must win: %+v", got)
	}

	bare := http.Header{}
	if got := interceptBeforeAuth(interceptRequest{Model: modelPrefix + "claude-sonnet-5", Headers: bare}); got != nil {
		t.Fatalf("no explicit session must be a no-op: %+v", got)
	}
}

func TestHeaderValueCaseInsensitive(t *testing.T) {
	headers := http.Header{"X-CommandCode-Session": []string{"v"}}
	if got := headerValue(headers, sessionHeader); got != "v" {
		t.Fatalf("non-canonical casing must still resolve: %q", got)
	}
}

func TestResolveProviderSessionID(t *testing.T) {
	req1 := rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		AuthID:   "auth-1",
		Metadata: map[string]any{"canonical_session_id": "conv-1"},
	}}
	id1, err := resolveProviderSessionID(req1, "sk-alpha")
	if err != nil {
		t.Fatalf("resolveProviderSessionID: %v", err)
	}
	id1Repeat, err := resolveProviderSessionID(req1, "sk-alpha")
	if err != nil || id1 != id1Repeat {
		t.Fatalf("same canonical session must be stable: %q vs %q (%v)", id1, id1Repeat, err)
	}
	if len(id1) != 36 || id1[14] != '4' {
		t.Fatalf("derived provider session id must be v4 UUID: %q", id1)
	}

	// Auth/key/session changes isolate the derived provider session id.
	otherAuth := req1
	otherAuth.AuthID = "auth-2"
	idOtherAuth, err := resolveProviderSessionID(otherAuth, "sk-alpha")
	if err != nil || idOtherAuth == id1 {
		t.Fatalf("different auth must isolate provider session id: %q vs %q (%v)", idOtherAuth, id1, err)
	}
	idOtherKey, err := resolveProviderSessionID(req1, "sk-beta")
	if err != nil || idOtherKey == id1 {
		t.Fatalf("different key must isolate provider session id: %q vs %q (%v)", idOtherKey, id1, err)
	}

	// Derived session id works when canonical_session_id is absent.
	derivedReq := rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		AuthID:   "auth-1",
		Metadata: map[string]any{"derived_session_id": "ctx:v1:hash"},
	}}
	d1, err := resolveProviderSessionID(derivedReq, "sk-alpha")
	d2, err2 := resolveProviderSessionID(derivedReq, "sk-alpha")
	if err != nil || err2 != nil || d1 == "" || d1 != d2 {
		t.Fatalf("derived_session_id must produce a stable id: %q vs %q (%v / %v)", d1, d2, err, err2)
	}

	// Without any session metadata, a fresh random UUIDv4 fallback is returned.
	bareReq := rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{AuthID: "auth-1"}}
	r1, err := resolveProviderSessionID(bareReq, "sk-alpha")
	r2, err2 := resolveProviderSessionID(bareReq, "sk-alpha")
	if err != nil || err2 != nil || len(r1) != 36 || r1[14] != '4' || r1 == r2 {
		t.Fatalf("bare request must fall back to fresh random UUIDv4: %q vs %q (%v / %v)", r1, r2, err, err2)
	}
}
