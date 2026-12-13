// Package reactions implements durable, idempotent Slack-style emoji reactions
// attached to canonical agent-bus message IDs without polluting inbox unread counts.
// Follows GoF Strategy (`ReactionStore`: NATS JetStream KV `ABREACT_<ns>`, local filesystem
// fallback, and in-memory test store) and EIP Idempotent Receiver semantics.
package reactions

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

const (
	MaxEmojiBytes      = 32
	MaxReactionsPerMsg = 256
)

var (
	shortcodeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_+-]{0,31}$`)
	ctrlCharRe  = regexp.MustCompile(`[\x00-\x1f\x7f]`)
)

type emojiDef struct {
	canonical string
	unicode   string
	aliases   []string
}

var canonicalEmojiTable = []emojiDef{
	{canonical: "thumbsup", unicode: "👍", aliases: []string{"+1", "like", "approve", "yes"}},
	{canonical: "thumbsdown", unicode: "👎", aliases: []string{"-1", "dislike", "no"}},
	{canonical: "eyes", unicode: "👀", aliases: []string{"looking", "seen", "watching"}},
	{canonical: "white_check_mark", unicode: "✅", aliases: []string{"check", "done", "checkmark", "ok"}},
	{canonical: "rocket", unicode: "🚀", aliases: []string{"ship", "shipped", "launch"}},
	{canonical: "heart", unicode: "❤️", aliases: []string{"love"}},
	{canonical: "tada", unicode: "🎉", aliases: []string{"party", "celebrate"}},
	{canonical: "fire", unicode: "🔥", aliases: []string{"hot"}},
	{canonical: "100", unicode: "💯", aliases: []string{"hundred"}},
	{canonical: "warning", unicode: "⚠️", aliases: []string{"warn", "caution"}},
	{canonical: "x", unicode: "❌", aliases: []string{"cross", "fail", "blocked"}},
	{canonical: "question", unicode: "❓", aliases: []string{"q"}},
	{canonical: "thinking_face", unicode: "🤔", aliases: []string{"thinking", "hmm"}},
	{canonical: "wave", unicode: "👋", aliases: []string{"hi", "hello"}},
	{canonical: "clap", unicode: "👏", aliases: []string{"applause"}},
	{canonical: "wrench", unicode: "🔧", aliases: []string{"fix", "tool"}},
	{canonical: "bug", unicode: "🐛", aliases: []string{"defect"}},
	{canonical: "memo", unicode: "📝", aliases: []string{"note", "docs"}},
	{canonical: "bulb", unicode: "💡", aliases: []string{"idea"}},
	{canonical: "hourglass", unicode: "⏳", aliases: []string{"waiting", "pending"}},
	{canonical: "pray", unicode: "🙏", aliases: []string{"thanks", "please"}},
	{canonical: "sparkles", unicode: "✨", aliases: []string{"polish"}},
	{canonical: "stop_sign", unicode: "🛑", aliases: []string{"stop", "halt"}},
}

var (
	aliasToCanonical   = map[string]string{}
	canonicalToUnicode = map[string]string{}
	unicodeToCanonical = map[string]string{}
)

func init() {
	for _, def := range canonicalEmojiTable {
		aliasToCanonical[def.canonical] = def.canonical
		canonicalToUnicode[def.canonical] = def.unicode
		unicodeToCanonical[def.unicode] = def.canonical
		// Strip trailing FE0F variation selector so both "❤" and "❤️" unify cleanly.
		stripped := strings.ReplaceAll(def.unicode, "\ufe0f", "")
		if stripped != "" && stripped != def.unicode {
			unicodeToCanonical[stripped] = def.canonical
		}
		for _, alias := range def.aliases {
			aliasToCanonical[alias] = def.canonical
		}
	}
}

// NormalizeEmoji validates and normalizes a Slack shortcode (`:thumbsup:`, `thumbsup`, `+1`)
// or Unicode emoji (`👍`, `👀`, `✅`, etc.) into a canonical shortcode key and display Unicode glyph.
// Rejects arbitrary prose, whitespace, control characters, and oversized inputs.
func NormalizeEmoji(raw string) (canonical string, glyph string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", buserr.New("invalid_reaction", "reaction emoji cannot be empty")
	}
	if hits := secrets.Scan(s); len(hits) > 0 {
		return "", "", buserr.New("secret_detected", fmt.Sprintf("refused: reaction emoji looks like it contains a secret (%s). Nothing was updated.", hits[0]))
	}
	if strings.HasPrefix(s, ":") && strings.HasSuffix(s, ":") && len(s) > 2 {
		if hits := secrets.Scan(s[1 : len(s)-1]); len(hits) > 0 {
			return "", "", buserr.New("secret_detected", fmt.Sprintf("refused: reaction emoji looks like it contains a secret (%s). Nothing was updated.", hits[0]))
		}
	}
	if len(s) > MaxEmojiBytes || ctrlCharRe.MatchString(s) || strings.ContainsAny(s, " \t\r\n") {
		return "", "", buserr.New("invalid_reaction", fmt.Sprintf("invalid reaction emoji %q: expected a Slack shortcode (e.g. thumbsup, eyes) or single emoji", raw))
	}

	// Direct Unicode emoji match (with or without FE0F variation selector).
	if canon, ok := unicodeToCanonical[s]; ok {
		return canon, canonicalToUnicode[canon], nil
	}
	stripped := strings.ReplaceAll(s, "\ufe0f", "")
	if canon, ok := unicodeToCanonical[stripped]; ok {
		return canon, canonicalToUnicode[canon], nil
	}

	// Shortcode normalization (strip optional wrapping colons `:thumbsup:` -> `thumbsup`).
	if strings.HasPrefix(s, ":") && strings.HasSuffix(s, ":") && len(s) > 2 {
		s = s[1 : len(s)-1]
	}
	lower := strings.ToLower(s)
	if canon, ok := aliasToCanonical[lower]; ok {
		return canon, canonicalToUnicode[canon], nil
	}
	if shortcodeRe.MatchString(lower) {
		return lower, canonicalToUnicode[lower], nil
	}

	// Accept any single compact non-ASCII Unicode emoji/symbol sequence (1..16 bytes, no ASCII letters/digits/punctuation).
	if isCompactUnicodeEmoji(s) {
		return s, s, nil
	}

	return "", "", buserr.New("invalid_reaction", fmt.Sprintf("invalid reaction emoji %q: expected a Slack shortcode (e.g. thumbsup, eyes) or single emoji", raw))
}

func isCompactUnicodeEmoji(s string) bool {
	if len(s) == 0 || len(s) > 16 || !utf8.ValidString(s) {
		return false
	}
	hasSymbol := false
	for _, r := range s {
		if r < 128 {
			return false
		}
		if r == 0x200d || r == 0xfe0f || r == 0x20e3 {
			continue
		}
		if unicode.Is(unicode.So, r) || unicode.Is(unicode.Sk, r) || (r >= 0x1F000 && r <= 0x1FAFF) || (r >= 0x2600 && r <= 0x27BF) {
			hasSymbol = true
			continue
		}
		return false
	}
	return hasSymbol
}

// ReactionEntry is one persisted actor reaction on a target envelope.
type ReactionEntry struct {
	Emoji     string                 `json:"emoji"`
	Unicode   string                 `json:"unicode,omitempty"`
	Actor     string                 `json:"actor"`
	ActorKind string                 `json:"actor_kind,omitempty"`
	Operator  *identity.OperatorInfo `json:"operator,omitempty"`
	At        string                 `json:"at"`
}

// TargetRecord is the canonical per-envelope document persisted in JetStream KV or local JSON.
type TargetRecord struct {
	SchemaVersion int             `json:"schema_version"`
	TargetID      string          `json:"target_id"`
	Room          string          `json:"room,omitempty"`
	Thread        string          `json:"thread,omitempty"`
	Entries       []ReactionEntry `json:"entries"`
	UpdatedAt     string          `json:"updated_at"`
}

// ReactionActor identifies one peer or human operator who applied a reaction.
type ReactionActor struct {
	Address   string                 `json:"address"`
	ActorKind string                 `json:"actor_kind"`
	Operator  *identity.OperatorInfo `json:"operator,omitempty"`
	At        string                 `json:"at"`
}

// ReactionGroup aggregates all actors who applied one normalized emoji to a message.
type ReactionGroup struct {
	Emoji   string          `json:"emoji"`
	Unicode string          `json:"unicode,omitempty"`
	Count   int             `json:"count"`
	Actors  []ReactionActor `json:"actors"`
}

// ReactionSummary is the client-facing aggregated reaction view for one target envelope.
type ReactionSummary struct {
	TargetID string          `json:"target_id"`
	Room     string          `json:"room,omitempty"`
	Thread   string          `json:"thread,omitempty"`
	Total    int             `json:"total"`
	Groups   []ReactionGroup `json:"groups"`
}

// MutateInput parameterizes Add and Remove on ReactionStore.
type MutateInput struct {
	TargetID  string
	Room      string
	Thread    string
	Emoji     string
	Actor     string
	ActorKind string
	Operator  *identity.OperatorInfo
	At        string
}

// MutateResult reports whether a reaction mutation changed state alongside the updated summary.
type MutateResult struct {
	TargetID string          `json:"target_id"`
	Room     string          `json:"room,omitempty"`
	Thread   string          `json:"thread,omitempty"`
	Emoji    string          `json:"emoji"`
	Unicode  string          `json:"unicode,omitempty"`
	Actor    string          `json:"actor"`
	Changed  bool            `json:"changed"`
	Summary  ReactionSummary `json:"summary"`
}

// ListFilter scopes ReactionStore.List queries.
type ListFilter struct {
	TargetID  string
	TargetIDs []string
	Room      string
	Actor     string
	Limit     int
}

// Summarize aggregates raw entries into deterministic count-descending ReactionGroups.
func Summarize(rec *TargetRecord) ReactionSummary {
	if rec == nil {
		return ReactionSummary{Groups: []ReactionGroup{}}
	}
	byEmoji := make(map[string]*ReactionGroup)
	for _, e := range rec.Entries {
		grp, ok := byEmoji[e.Emoji]
		if !ok {
			glyph := e.Unicode
			if glyph == "" {
				glyph = canonicalToUnicode[e.Emoji]
			}
			grp = &ReactionGroup{
				Emoji:   e.Emoji,
				Unicode: glyph,
				Actors:  []ReactionActor{},
			}
			byEmoji[e.Emoji] = grp
		}
		kind := e.ActorKind
		if kind == "" {
			kind = "agent"
		}
		grp.Actors = append(grp.Actors, ReactionActor{
			Address:   e.Actor,
			ActorKind: kind,
			Operator:  e.Operator,
			At:        e.At,
		})
		grp.Count = len(grp.Actors)
	}

	groups := make([]ReactionGroup, 0, len(byEmoji))
	total := 0
	for _, grp := range byEmoji {
		sort.Slice(grp.Actors, func(i, j int) bool {
			if grp.Actors[i].At != grp.Actors[j].At {
				return grp.Actors[i].At < grp.Actors[j].At
			}
			return grp.Actors[i].Address < grp.Actors[j].Address
		})
		total += grp.Count
		groups = append(groups, *grp)
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].Count != groups[j].Count {
			return groups[i].Count > groups[j].Count
		}
		return groups[i].Emoji < groups[j].Emoji
	})

	return ReactionSummary{
		TargetID: rec.TargetID,
		Room:     rec.Room,
		Thread:   rec.Thread,
		Total:    total,
		Groups:   groups,
	}
}
