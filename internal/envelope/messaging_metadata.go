package envelope

import (
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The v1 signing tuple covers refs on every transport. A single scoped URI
// carries extension metadata without changing signed protocol schemas or
// smuggling metadata into the human-readable body. It conveys no authority.
const MessagingReference = "urn:agent-bus:spi:v1?"

// ParseMessagingMetadata accepts only known, canonical values from the
// versioned URI. Other references pass through the transport unchanged.
func ParseMessagingMetadata(ref string) (url.Values, bool) {
	raw, ok := strings.CutPrefix(ref, MessagingReference)
	if !ok || raw == "" {
		return nil, false
	}
	values, err := url.ParseQuery(raw)
	if err != nil || raw != values.Encode() {
		return nil, false
	}
	for name, fields := range values {
		if len(fields) != 1 {
			return nil, false
		}
		switch name {
		case "correlation", "submission":
			if !IDRe.MatchString(fields[0]) {
				return nil, false
			}
		case "deadline":
			if _, err := time.Parse(time.RFC3339Nano, fields[0]); err != nil {
				return nil, false
			}
		case "ttl":
			if ttl, err := strconv.ParseUint(fields[0], 10, 64); err != nil || ttl == 0 {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	return values, true
}
