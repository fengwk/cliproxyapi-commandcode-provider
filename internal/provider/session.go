package provider

import (
	"net/http"
	"strings"

	"github.com/fengwk/cliproxyapi-commandcode-provider/internal/commandcode"
)

const (
	// providerSessionHeader is the official CommandCode Provider API session
	// header required on /provider/v1 chat endpoints.
	providerSessionHeader = "CommandCode-Session-Id"
	// sessionHeader is the plugin's explicit client session signal adapted
	// before auth.
	sessionHeader = "x-commandcode-session"
	// maxExplicitSessionLen matches both CommandCode's Provider API limit and
	// CPA's explicit session ID bound.
	maxExplicitSessionLen = 256
)

// explicitSessionHeaders lists CommandCode-accepted client session headers that
// CPA's built-in session extractor does not natively recognize, checked in
// priority order when X-Session-Affinity is absent.
var explicitSessionHeaders = []string{
	providerSessionHeader,
	sessionHeader,
	"x-deepseek-harness-session-id",
	"agent-session-id",
}

// canonicalSessionID reads CPA's canonical session identity from plugin
// metadata. It is the only authoritative session input; the plugin never
// reconstructs sessions from request content.
func canonicalSessionID(metadata map[string]any) string {
	return metadataSessionValue(metadata, "canonical_session_id")
}

// derivedSessionID reads CPA's fallback context-derived session identity when
// session affinity is disabled and the client sent no explicit session header.
func derivedSessionID(metadata map[string]any) string {
	return metadataSessionValue(metadata, "derived_session_id")
}

func metadataSessionValue(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, ok := metadata[key]
	if !ok {
		return ""
	}
	text, ok := value.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(text)
}

// resolveProviderSessionID returns the stable per-conversation UUID sent as
// CommandCode-Session-Id on /provider/v1 chat endpoints. When CPA provides a
// canonical or derived session identity plus an auth scope, it derives a
// deterministic, credential-isolated v4-format UUID (identical to CLI threadId
// isolation); when either session metadata or auth scope is absent, it
// generates a fresh random UUIDv4 so requests never fail with
// session_id_required.
func resolveProviderSessionID(req rpcExecutorRequest, key string) (string, error) {
	session := canonicalSessionID(req.Metadata)
	if session == "" {
		session = derivedSessionID(req.Metadata)
	}
	if session != "" && strings.TrimSpace(req.AuthID) != "" {
		id, err := commandcode.DeriveSessionID(key, req.AuthID, session)
		if err != nil {
			return "", localError(err)
		}
		return id, nil
	}
	id, err := commandcode.NewRandomUUIDv4()
	if err != nil {
		return "", localError(err)
	}
	return id, nil
}

// normalizeExplicitSession validates an explicit client-supplied session header
// value against the official printable-ASCII / 256-byte limit before adapting
// it into CPA's X-Session-Affinity header.
func normalizeExplicitSession(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxExplicitSessionLen {
		return ""
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] > 0x7e {
			return ""
		}
	}
	return trimmed
}

// headerValue performs a case-insensitive header lookup tolerant of the
// non-canonical key casing that can survive the RPC boundary.
func headerValue(headers http.Header, name string) string {
	if len(headers) == 0 {
		return ""
	}
	if value := headers.Get(name); value != "" {
		return value
	}
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if value != "" {
				return value
			}
		}
	}
	return ""
}

// isCommandCodeModel reports whether a model id belongs to this provider.
func isCommandCodeModel(model string) bool {
	return strings.HasPrefix(strings.TrimSpace(model), modelPrefix)
}

// interceptRequest is the projection of pluginapi.RequestInterceptRequest used
// by the before-auth adapter.
type interceptRequest struct {
	Model          string
	RequestedModel string
	Headers        http.Header
}

// interceptBeforeAuth adapts an explicit CommandCode session header
// (CommandCode-Session-Id, x-commandcode-session, x-deepseek-harness-session-id,
// agent-session-id) into X-Session-Affinity so CPA can bind session affinity.
// It does nothing when the request is not a CommandCode model, when no valid
// explicit session is present, or when an affinity header already exists. The
// request body is never rewritten.
func interceptBeforeAuth(req interceptRequest) map[string][]string {
	if !isCommandCodeModel(req.Model) && !isCommandCodeModel(req.RequestedModel) {
		return nil
	}
	if strings.TrimSpace(headerValue(req.Headers, "X-Session-Affinity")) != "" {
		return nil
	}
	for _, name := range explicitSessionHeaders {
		if session := normalizeExplicitSession(headerValue(req.Headers, name)); session != "" {
			return map[string][]string{"X-Session-Affinity": {session}}
		}
	}
	return nil
}
