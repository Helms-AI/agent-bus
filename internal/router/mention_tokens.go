package router

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ryanhelms/agent-bus/internal/envelope"
)

// Only standalone handles in prose are actionable. Never infer a reply
// obligation from prose, including text following an @handle.
func mentionTokens(body string) []string {
	var tokens []string
	var fence string
	var inline int
	var quote rune
	for line := range strings.SplitSeq(body, "\n") {
		trim := strings.TrimSpace(line)
		if fence != "" {
			if rest, ok := strings.CutPrefix(trim, fence); ok && strings.Trim(rest, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(trim, ">") || strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") {
			continue
		}
		if strings.HasPrefix(trim, "```") || strings.HasPrefix(trim, "~~~") {
			fence = trim[:len(trim)-len(strings.TrimLeft(trim, trim[:1]))]
			continue
		}
		for i := 0; i < len(line); {
			ch, size := utf8.DecodeRuneInString(line[i:])
			before, _ := utf8.DecodeLastRuneInString(line[:i])
			i += size
			if quote != 0 {
				if ch == quote {
					quote = 0
				}
				continue
			}
			if ch == '`' {
				width := 1
				for i < len(line) && line[i] == '`' {
					width++
					i++
				}
				if inline == 0 {
					inline = width
				} else if inline == width {
					inline = 0
				}
				continue
			}
			if inline != 0 {
				continue
			}
			boundary := i == size || unicode.IsSpace(before) || strings.ContainsRune("([{,:;!", before)
			if !boundary {
				continue
			}
			switch ch {
			case '"', '\'':
				quote = ch
			case '“':
				quote = '”'
			case '‘':
				quote = '’'
			case '@':
				start := i
				for i < len(line) && handleByte(line[i]) {
					i++
				}
				next, _ := utf8.DecodeRuneInString(line[i:])
				if i < len(line) && !unicode.IsSpace(next) && !strings.ContainsRune(",;:!?)]}…", next) {
					continue
				}
				token := strings.TrimRight(line[start:i], ".")
				if envelope.AgentRe.MatchString(token) {
					tokens = append(tokens, token)
				}
			}
		}
	}
	return tokens
}

func handleByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_'
}
