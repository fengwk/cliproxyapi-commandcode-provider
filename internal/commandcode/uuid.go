package commandcode

import (
	"crypto/rand"
	"fmt"
)

// NewRandomUUIDv4 generates a cryptographically random RFC 4122 UUIDv4. It is
// used only as a Provider API fallback when the host supplies neither a
// canonical nor a derived session id, so upstream requests never omit the
// required CommandCode-Session-Id header.
func NewRandomUUIDv4() (string, error) {
	var bits [16]byte
	if _, err := rand.Read(bits[:]); err != nil {
		return "", responseStateError("failed to generate session id")
	}
	bits[6] = bits[6]&0x0f | 0x40
	bits[8] = bits[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", bits[0:4], bits[4:6], bits[6:8], bits[8:10], bits[10:16]), nil
}

// isValidUUID reports whether s is a canonical 8-4-4-4-12 hexadecimal UUID.
// The CLI validates threadId with a UUID schema; this mirrors that contract
// without pulling in an external dependency.
func isValidUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !isHexDigit(c) {
				return false
			}
		}
	}
	return true
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// isValidProjectSlug validates the value sent as x-project-slug. The plugin
// always uses a fixed synthetic slug, so this is only used by tests.
func isValidProjectSlug(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}
