package envelope

import (
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/Helms-AI/agent-bus/internal/markers"
)

var (
	reMentionPrefix = regexp.MustCompile(`(?s)^@([A-Za-z0-9][A-Za-z0-9_.-]{0,63})(?::\s*|\s+|$)(.*)$`)
	rePersonFooter  = regexp.MustCompile(`(?m)^bus-(?:meta|id): `)
)

// PersonMessage captures the parsed conversational directive from a human message.
type PersonMessage struct {
	To      *string `json:"to"`
	Marker  string  `json:"marker"`
	Subject string  `json:"subject"`
	Body    string  `json:"body"`
}

// PersonOptions customizes ParsePersonText.
type PersonOptions struct {
	IsAgent func(string) bool
	MaxBody int
}

// ParsePersonText parses an optional @agent prefix and optional leading PERSON_MARKERS verb.
// Returns nil when the input has no content.
func ParsePersonText(text string, opts ...PersonOptions) *PersonMessage {
	var cfg PersonOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}

	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	var clean strings.Builder
	clean.Grow(len(normalized))
	for _, r := range normalized {
		if isStripControlRune(r) {
			continue
		}
		clean.WriteRune(r)
	}

	s := strings.TrimSpace(clean.String())
	if s == "" {
		return nil
	}

	var to *string
	if m := reMentionPrefix.FindStringSubmatch(s); len(m) == 3 {
		candidate := m[1]
		if cfg.IsAgent == nil || cfg.IsAgent(candidate) {
			to = &candidate
			s = strings.TrimSpace(m[2])
		}
	}
	if s == "" {
		return nil
	}

	marker := "ASK"
	content := s
	for _, cmd := range markers.PersonMarkers {
		if s == cmd || s == cmd+":" {
			marker = cmd
			content = cmd
			break
		}
		if strings.HasPrefix(s, cmd+":") {
			rest := strings.TrimSpace(s[len(cmd)+1:])
			marker = cmd
			if rest == "" {
				content = cmd
			} else {
				content = rest
			}
			break
		}
		if strings.HasPrefix(s, cmd+" ") || strings.HasPrefix(s, cmd+"\n") || strings.HasPrefix(s, cmd+"\t") {
			rest := strings.TrimSpace(s[len(cmd)+1:])
			marker = cmd
			if rest == "" {
				content = cmd
			} else {
				content = rest
			}
			break
		}
	}

	// Indent any bus-meta:/bus-id: footer lines so human prose cannot forge wire footers.
	safeContent := rePersonFooter.ReplaceAllString(content, " $0")

	firstLine, _, hasNewline := strings.Cut(safeContent, "\n")
	// Tabs in subject collapse to single spaces.
	subjCandidate := strings.TrimSpace(strings.ReplaceAll(firstLine, "\t", " "))
	if subjCandidate == "" {
		subjCandidate = marker
	}

	subject := truncateRunesUTF16(subjCandidate, MaxSubjectLength)

	body := ""
	if hasNewline || utf16Len(safeContent) > MaxSubjectLength {
		body = safeContent
		if cfg.MaxBody > 0 && len(body) > cfg.MaxBody {
			body = truncateUTF8Bytes(body, cfg.MaxBody)
		}
	}

	return &PersonMessage{
		To:      to,
		Marker:  marker,
		Subject: subject,
		Body:    body,
	}
}

func truncateRunesUTF16(s string, maxUnits int) string {
	if utf16Len(s) <= maxUnits {
		return s
	}
	limit := maxUnits - 1
	var b strings.Builder
	used := 0
	for _, r := range s {
		n := len(utf16.Encode([]rune{r}))
		if used+n > limit {
			break
		}
		b.WriteRune(r)
		used += n
	}
	b.WriteRune('…')
	return b.String()
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && (s[n]&0xc0) == 0x80 {
		n--
	}
	return s[:n]
}
