package audit

import (
	"errors"
	"regexp"
	"slices"
)

// FieldKind describes the scalar metadata permitted in an audit payload.
type FieldKind uint8

const (
	FieldCount FieldKind = iota + 1
	FieldBool
	FieldDigest
	FieldEnum
)

// FieldRule admits counts, booleans, lowercase Git/SHA-256 digests, or fixed
// strings from Values. Values are application constants, never request data.
type FieldRule struct {
	Kind   FieldKind
	Values []string
}

// PayloadSchema maps actions to the fields allowed in their audit records.
// Actions without a schema may only write an empty payload.
type PayloadSchema map[string]map[string]FieldRule

var (
	errPayloadPolicy = errors.New("audit: payload does not match the action's metadata allowlist")
	digestPattern    = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)
)

func (s PayloadSchema) project(action string, payload map[string]any) (map[string]any, error) {
	fields := s[action]
	out := make(map[string]any, len(payload))
	for k, value := range payload {
		if !fields[k].accepts(value) {
			return nil, errPayloadPolicy
		}
		out[k] = value
	}
	return out, nil
}

func (r FieldRule) accepts(v any) bool {
	switch r.Kind {
	case FieldCount:
		switch n := v.(type) {
		case int:
			return n >= 0 && uint64(n) < maxSeqBound
		case int64:
			return n >= 0 && uint64(n) < maxSeqBound
		case uint64:
			return n < maxSeqBound
		case float64: // encoding/json uses float64 for counts restored from Outbox.
			return n >= 0 && n < float64(maxSeqBound) && float64(uint64(n)) == n
		}
	case FieldBool:
		_, ok := v.(bool)
		return ok
	case FieldDigest:
		s, ok := v.(string)
		return ok && digestPattern.MatchString(s)
	case FieldEnum:
		s, ok := v.(string)
		return ok && slices.Contains(r.Values, s)
	}
	return false
}
