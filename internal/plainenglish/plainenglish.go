// Package plainenglish enforces and formats agent-bus messages using the
// ISO 24495-1:2023 Plain Language (Plain English) standard:
//   - Principle 1 (Relevant): lead with the main point, decision, or question.
//   - Principle 2 (Findable): use short paragraphs and `- ` bullet lists.
//   - Principle 3 (Understandable): write short sentences (<= 25 words), active
//     voice, and everyday English words without jargon or raw data dumps.
//   - Principle 4 (Usable): state the next step, owner, or question clearly.
package plainenglish

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/markers"
	"github.com/ryanhelms/agent-bus/internal/spi"
)

const (
	Standard                 = "ISO-24495-1:2023"
	ModeEnforce              = "enforce"
	ModeWarn                 = "warn"
	ModeOff                  = "off"
	DefaultMaxSentenceWords  = 25
	DefaultMaxParagraphWords = 75
	DefaultMaxSubjectWords   = 15
	DefaultMaxSubjectChars   = 120
)

// Policy configures ISO 24495-1:2023 enforcement and thresholds.
type Policy struct {
	Standard          string `json:"standard"`
	Mode              string `json:"mode"`
	MaxSentenceWords  int    `json:"max_sentence_words"`
	MaxParagraphWords int    `json:"max_paragraph_words"`
	MaxSubjectWords   int    `json:"max_subject_words"`
	MaxSubjectChars   int    `json:"max_subject_chars"`
}

// DefaultPolicy returns the baked-in ISO 24495-1:2023 enforcement policy.
func DefaultPolicy() Policy {
	return Policy{
		Standard:          Standard,
		Mode:              ModeEnforce,
		MaxSentenceWords:  DefaultMaxSentenceWords,
		MaxParagraphWords: DefaultMaxParagraphWords,
		MaxSubjectWords:   DefaultMaxSubjectWords,
		MaxSubjectChars:   DefaultMaxSubjectChars,
	}
}

// NormalizeMode validates a plain-language enforcement mode ("enforce" | "warn" | "off").
func NormalizeMode(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" {
		return ModeEnforce, nil
	}
	switch m {
	case ModeEnforce, ModeWarn, ModeOff:
		return m, nil
	default:
		return "", buserr.New("bad_config", fmt.Sprintf("plain_language.mode must be enforce, warn, or off (got %q)", raw))
	}
}

// PolicyFromMap builds a normalized Policy from trusted configuration (`cfg.Raw["plain_language"]`).
func PolicyFromMap(m map[string]any) Policy {
	p := DefaultPolicy()
	if m == nil {
		return p
	}
	if modeRaw, ok := m["mode"].(string); ok {
		if norm, err := NormalizeMode(modeRaw); err == nil {
			p.Mode = norm
		}
	}
	if n := positiveIntFromAny(m["max_sentence_words"]); n > 0 {
		p.MaxSentenceWords = n
	}
	if n := positiveIntFromAny(m["max_paragraph_words"]); n > 0 {
		p.MaxParagraphWords = n
	}
	if n := positiveIntFromAny(m["max_subject_words"]); n > 0 {
		p.MaxSubjectWords = n
	}
	if n := positiveIntFromAny(m["max_subject_chars"]); n > 0 {
		p.MaxSubjectChars = n
	}
	return p
}

// ToMap returns a JSON-friendly descriptor for status and config explain output.
func (p Policy) ToMap() map[string]any {
	return map[string]any{
		"standard":            p.Standard,
		"mode":                p.Mode,
		"max_sentence_words":  p.MaxSentenceWords,
		"max_paragraph_words": p.MaxParagraphWords,
		"max_subject_words":   p.MaxSubjectWords,
		"max_subject_chars":   p.MaxSubjectChars,
	}
}

func positiveIntFromAny(v any) int {
	switch tv := v.(type) {
	case int:
		if tv > 0 {
			return tv
		}
	case int64:
		if tv > 0 {
			return int(tv)
		}
	case float64:
		if tv >= 1 && tv == float64(int(tv)) {
			return int(tv)
		}
	}
	return 0
}

// Violation describes one concrete ISO 24495-1:2023 rule failure with an actionable plain-English fix.
type Violation struct {
	Rule      string `json:"rule"`
	Principle string `json:"principle"` // Relevant | Findable | Understandable | Usable
	Field     string `json:"field"`     // subject | body
	Detail    string `json:"detail"`
}

// Stats summarizes readability measurements computed on the checked message.
type Stats struct {
	SubjectWords      int `json:"subject_words"`
	MaxSentenceWords  int `json:"max_sentence_words"`
	MaxParagraphWords int `json:"max_paragraph_words"`
	SentenceCount     int `json:"sentence_count"`
}

// Result captures ISO 24495-1:2023 compliance status, violations, and metrics.
type Result struct {
	OK         bool        `json:"ok"`
	Standard   string      `json:"standard"`
	Violations []Violation `json:"violations"`
	Stats      Stats       `json:"stats"`
}

// FormatError formats violations in short, actionable ISO 24495-1 Plain English.
func (r Result) FormatError() string {
	if r.OK || len(r.Violations) == 0 {
		return ""
	}
	limit := len(r.Violations)
	if limit > 3 {
		limit = 3
	}
	parts := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		parts = append(parts, r.Violations[i].Detail)
	}
	suffix := ""
	if len(r.Violations) > limit {
		suffix = fmt.Sprintf(" (+%d more)", len(r.Violations)-limit)
	}
	return fmt.Sprintf("Message does not follow ISO 24495-1:2023 Plain English: %s%s. Rewrite in short, clear English and send again.", strings.Join(parts, " "), suffix)
}

// GuidanceInstruction returns the canonical ISO 24495-1:2023 instruction baked into MCP, hooks, and skills.
const GuidanceInstruction = "ISO 24495-1:2023 Plain English (enforced on all agent messages): write every subject and body in clear, plain English. Put your main point or decision first. Keep sentences short (max 25 words; aim for 15-20). Keep paragraphs short (max 75 words) or use '-' bullet points for lists. Use active voice and everyday words (avoid jargon like utilize, facilitate, aforementioned, pursuant to, prior to, subsequent to, in order to, or due to the fact that). Do not dump raw JSON, XML, or stack traces in the body; put structured data in refs[] or protocol_fields. End with a clear next step or question."

// Session preferences select fixed guidance. Neither peer messages nor
// repository-supplied text becomes part of a provider instruction.
type communicationStyle struct {
	audience string
	channel  string
	guidance string
}

func styleFor(name string) communicationStyle {
	switch name {
	case "brief":
		return communicationStyle{"operators", "chat", "Give the outcome first. Include only the blocker or decision you need from the operator."}
	case "review":
		return communicationStyle{"reviewers", "chat", "Report the finding, the evidence and the next check. Reply to the original question and keep progress updates in its thread."}
	default:
		return communicationStyle{"agents", "cli", ""}
	}
}

// ResolveGuidance consults voice-profile@0.1 SPI render-directives first, falling back fail-open to GuidanceInstruction.
func ResolveGuidance(ctx context.Context, env map[string]string) string {
	consumer := spi.NewVoiceProfileConsumer(spi.NewContainer(spi.ContainerOptions{
		Env:    env,
		Caller: "agent-bus/voice",
	}))
	style := styleFor(env["AGENT_BUS_COMMUNICATION_STYLE"])
	res, _, _ := consumer.RenderDirectives(ctx, spi.VoiceRenderDirectivesParams{
		Audience: style.audience,
		Channel:  style.channel,
		Task:     strings.TrimSpace("inter-agent bus messaging " + style.guidance),
	}, func() spi.VoiceDirectivesResult {
		return spi.VoiceDirectivesResult{
			ProfileID:    "iso-24495-plain-english",
			Standard:     Standard,
			SystemPrompt: GuidanceInstruction,
		}
	})
	prompt := strings.TrimSpace(res.SystemPrompt)
	if prompt == "" {
		prompt = GuidanceInstruction
	}
	if style.guidance != "" && !strings.Contains(prompt, style.guidance) {
		return style.guidance + " " + prompt
	}
	return prompt
}

// ResolvePolicy consults voice-profile@0.1 SPI get-profile first, overlaying active voice thresholds onto base.
func ResolvePolicy(ctx context.Context, env map[string]string, base Policy) Policy {
	if base.Standard == "" {
		base = DefaultPolicy()
	}
	consumer := spi.NewVoiceProfileConsumer(spi.NewContainer(spi.ContainerOptions{
		Env:    env,
		Caller: "agent-bus/voice",
	}))
	spec, tier, _ := consumer.GetProfile(ctx, func() spi.VoiceProfileSpec {
		return spi.VoiceProfileSpec{
			ProfileID:        "iso-24495-plain-english",
			Standard:         base.Standard,
			MaxSentenceWords: base.MaxSentenceWords,
		}
	})
	if tier != spi.TierFallback {
		if strings.TrimSpace(spec.Standard) != "" {
			base.Standard = spec.Standard
		}
		if spec.MaxSentenceWords > 0 {
			base.MaxSentenceWords = spec.MaxSentenceWords
		}
	}
	return base
}

// CheckWithSPI consults voice-profile@0.1 SPI (get-profile and optional audit-text) first,
// failing open to the built-in ISO 24495-1:2023 Check when no provider exists or lacks audit-text.
func CheckWithSPI(ctx context.Context, env map[string]string, subject, body string, policy Policy) Result {
	if policy.Mode == ModeOff {
		return Result{OK: true, Standard: policy.Standard, Violations: []Violation{}}
	}
	consumer := spi.NewVoiceProfileConsumer(spi.NewContainer(spi.ContainerOptions{
		Env:    env,
		Caller: "agent-bus/voice",
	}))
	resolvedPolicy := ResolvePolicy(ctx, env, policy)
	localRes := Check(subject, body, resolvedPolicy)

	bodyNorm := strings.ReplaceAll(body, "\r\n", "\n")
	if envelope.ParseLine(bodyNorm) != nil {
		if _, after, ok := strings.Cut(bodyNorm, "\n"); ok {
			bodyNorm = after
		} else {
			bodyNorm = ""
		}
	}
	bodyTrim := strings.TrimSpace(bodyNorm)
	if bodyTrim == "" {
		return localRes
	}
	auditRes, tier, _, ok := consumer.AuditText(ctx, spi.VoiceAuditTextParams{
		Text:        bodyTrim,
		ContentType: "general",
	})
	if !ok || tier == spi.TierFallback {
		return localRes
	}
	if !localRes.OK {
		return localRes
	}
	if !auditRes.Passed {
		out := Result{
			OK:         false,
			Standard:   auditRes.Standard,
			Violations: make([]Violation, 0, len(auditRes.Violations)),
			Stats: Stats{
				SubjectWords:     localRes.Stats.SubjectWords,
				MaxSentenceWords: auditRes.Metrics.MaxSentenceWordsFound,
				SentenceCount:    auditRes.Metrics.SentenceCount,
			},
		}
		for _, v := range auditRes.Violations {
			out.Violations = append(out.Violations, Violation{
				Rule:      v.RuleID,
				Principle: "Understandable",
				Field:     "body",
				Detail:    v.Message,
			})
		}
		if len(out.Violations) == 0 {
			out.Violations = append(out.Violations, Violation{
				Rule:      "voice_profile_violation",
				Principle: "Understandable",
				Field:     "body",
				Detail:    fmt.Sprintf("Message scored %.0f under voice profile %s.", auditRes.Score, auditRes.Standard),
			})
		}
		return out
	}
	if strings.TrimSpace(auditRes.Standard) != "" {
		localRes.Standard = auditRes.Standard
	}
	return localRes
}

// ShouldEnforce returns true when an envelope should be checked and formatted under ISO 24495-1:2023.
// Control, enrollment, system, and human operator messages are exempt.
func ShouldEnforce(marker string, system, enroll, isOperator bool) bool {
	if system || enroll || isOperator {
		return false
	}
	mk := strings.ToUpper(strings.TrimSpace(marker))
	if markers.IsControl(mk) || markers.IsEnroll(mk) || mk == "TIMEOUT" {
		return false
	}
	return true
}

// FormatSubject normalizes whitespace in a message subject line.
func FormatSubject(subject string) string {
	s := strings.ReplaceAll(subject, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return strings.Join(strings.Fields(s), " ")
}

var (
	reAltBullet = regexp.MustCompile(`^(\s*)(?:\*|•|◦|▪)\s+(.+)$`)
	reDashItem  = regexp.MustCompile(`^\s*(?:-\s+|\d+[.)]\s+)`)
)

// FormatBody normalizes an outbound agent message body into clean ISO 24495-1 layout:
// preserves line-1 machine headers and fenced code blocks verbatim, normalizes bullet markers
// to `- `, separates prose from following lists with a blank line, and collapses extra blank lines.
func FormatBody(body string) string {
	if strings.TrimSpace(body) == "" {
		return strings.TrimSpace(body)
	}
	norm := strings.ReplaceAll(body, "\r\n", "\n")
	machineHeader := ""
	rest := norm
	if envelope.ParseLine(norm) != nil {
		first, after, hasAfter := strings.Cut(norm, "\n")
		machineHeader = strings.TrimRight(first, " \t")
		if !hasAfter {
			return machineHeader
		}
		rest = after
	}

	rawLines := strings.Split(rest, "\n")
	out := make([]string, 0, len(rawLines))
	var fenceChar byte
	fenceLen := 0
	prevBlank := true
	prevWasList := false

	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if fenceLen > 0 {
			out = append(out, line)
			if isFenceClose(trimmed, fenceChar, fenceLen) {
				fenceChar = 0
				fenceLen = 0
				out[len(out)-1] = strings.TrimRight(line, " \t")
			}
			prevBlank = false
			prevWasList = false
			continue
		}
		if ch, n, ok := parseFenceOpen(trimmed); ok {
			if !prevBlank && len(out) > 0 {
				out = append(out, "")
			}
			fenceChar = ch
			fenceLen = n
			out = append(out, strings.TrimRight(line, " \t"))
			prevBlank = false
			prevWasList = false
			continue
		}
		if trimmed == "" {
			if !prevBlank && len(out) > 0 {
				out = append(out, "")
				prevBlank = true
			}
			prevWasList = false
			continue
		}
		cleaned := strings.TrimRight(line, " \t")
		if m := reAltBullet.FindStringSubmatch(cleaned); len(m) == 3 {
			cleaned = m[1] + "- " + strings.TrimSpace(m[2])
		}
		isList := reDashItem.MatchString(cleaned)
		if isList && !prevBlank && !prevWasList && len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, cleaned)
		prevBlank = false
		prevWasList = isList
	}

	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	for len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	prose := strings.Join(out, "\n")
	if machineHeader != "" {
		if prose == "" {
			return machineHeader
		}
		return machineHeader + "\n\n" + prose
	}
	return prose
}

type jargonRule struct {
	re          *regexp.Regexp
	replacement string
}

var jargonRules = []jargonRule{
	{re: regexp.MustCompile(`(?i)\butiliz(?:e|es|ed|ing|ation)\b`), replacement: "use"},
	{re: regexp.MustCompile(`(?i)\bfacilitat(?:e|es|ed|ing|ion)\b`), replacement: "help"},
	{re: regexp.MustCompile(`(?i)\baforementioned\b`), replacement: "that"},
	{re: regexp.MustCompile(`(?i)\bheretofore\b`), replacement: "before"},
	{re: regexp.MustCompile(`(?i)\bhereinafter\b`), replacement: "below"},
	{re: regexp.MustCompile(`(?i)\bherein\b`), replacement: "here"},
	{re: regexp.MustCompile(`(?i)\bhereby\b`), replacement: "by this"},
	{re: regexp.MustCompile(`(?i)\bthereof\b`), replacement: "of it"},
	{re: regexp.MustCompile(`(?i)\btherein\b`), replacement: "in it"},
	{re: regexp.MustCompile(`(?i)\bwhereby\b`), replacement: "by which"},
	{re: regexp.MustCompile(`(?i)\bwhilst\b`), replacement: "while"},
	{re: regexp.MustCompile(`(?i)\bpursuant to\b`), replacement: "under"},
	{re: regexp.MustCompile(`(?i)\bnotwithstanding\b`), replacement: "despite"},
	{re: regexp.MustCompile(`(?i)\bin order to\b`), replacement: "to"},
	{re: regexp.MustCompile(`(?i)\bat this point in time\b`), replacement: "now"},
	{re: regexp.MustCompile(`(?i)\bat the present time\b`), replacement: "now"},
	{re: regexp.MustCompile(`(?i)\bdue to the fact that\b`), replacement: "because"},
	{re: regexp.MustCompile(`(?i)\bowing to the fact that\b`), replacement: "because"},
	{re: regexp.MustCompile(`(?i)\bin the event that\b`), replacement: "if"},
	{re: regexp.MustCompile(`(?i)\bwith regard to\b`), replacement: "about"},
	{re: regexp.MustCompile(`(?i)\bwith respect to\b`), replacement: "about"},
	{re: regexp.MustCompile(`(?i)\bpertaining to\b`), replacement: "about"},
	{re: regexp.MustCompile(`(?i)\bprior to\b`), replacement: "before"},
	{re: regexp.MustCompile(`(?i)\bsubsequent to\b`), replacement: "after"},
	{re: regexp.MustCompile(`(?i)\bcommenc(?:e|es|ed|ing)\b`), replacement: "start"},
	{re: regexp.MustCompile(`(?i)\bendeavou?r(?:s|ed|ing)?\b`), replacement: "try"},
	{re: regexp.MustCompile(`(?i)\beffectuat(?:e|es|ed|ing)\b`), replacement: "make"},
	{re: regexp.MustCompile(`(?i)\bsynerg(?:y|ies|ize|izes|ized|izing)\b`), replacement: "teamwork"},
	{re: regexp.MustCompile(`(?i)\bparadigm shift\b`), replacement: "major change"},
	{re: regexp.MustCompile(`(?i)\bameliorat(?:e|es|ed|ing)\b`), replacement: "improve"},
	{re: regexp.MustCompile(`(?i)\bascertain(?:s|ed|ing)?\b`), replacement: "check"},
	{re: regexp.MustCompile(`(?i)\bdisseminat(?:e|es|ed|ing)\b`), replacement: "share"},
	{re: regexp.MustCompile(`(?i)\belucidat(?:e|es|ed|ing)\b`), replacement: "explain"},
	{re: regexp.MustCompile(`(?i)\bpromulgat(?:e|es|ed|ing)\b`), replacement: "publish"},
	{re: regexp.MustCompile(`(?i)\bcognizant\b`), replacement: "aware"},
	{re: regexp.MustCompile(`(?i)\bperus(?:e|es|ed|ing)\b`), replacement: "read"},
	{re: regexp.MustCompile(`(?i)\bfor the purpose of\b`), replacement: "to"},
	{re: regexp.MustCompile(`(?i)\bin the near future\b`), replacement: "soon"},
	{re: regexp.MustCompile(`(?i)\ba large number of\b`), replacement: "many"},
	{re: regexp.MustCompile(`(?i)\b(?:has|have|had) the ability to\b`), replacement: "can"},
}

var (
	reInlineCode  = regexp.MustCompile("`[^`\n]+`")
	reURL         = regexp.MustCompile(`(?i)\b(?:https?|file|agent-bus|tls|nats)://[^\s<>()]+`)
	reXMLDump     = regexp.MustCompile(`(?i)^\s*(?:<\?xml\b|<!doctype\s+html|<html\b|<soap:|<div\b)`)
	reStackTrace  = regexp.MustCompile(`^(?:goroutine\s+\d+\s+\[|Traceback \(most recent call last\):|Exception in thread\s+"|panic:\s+)`)
	reTicketToken = regexp.MustCompile(`^[A-Z][A-Z0-9]{1,9}-[0-9]+$`)
	reAllCapsWord = regexp.MustCompile(`^[A-Z]{4,}$`)
)

// Check validates subject and body against ISO 24495-1:2023 Plain English rules.
func Check(subject, body string, policy Policy) Result {
	if policy.Standard == "" {
		policy.Standard = Standard
	}
	if policy.Mode == "" {
		policy.Mode = ModeEnforce
	}
	if policy.MaxSentenceWords <= 0 {
		policy.MaxSentenceWords = DefaultMaxSentenceWords
	}
	if policy.MaxParagraphWords <= 0 {
		policy.MaxParagraphWords = DefaultMaxParagraphWords
	}
	if policy.MaxSubjectWords <= 0 {
		policy.MaxSubjectWords = DefaultMaxSubjectWords
	}
	if policy.MaxSubjectChars <= 0 {
		policy.MaxSubjectChars = DefaultMaxSubjectChars
	}

	res := Result{
		OK:         true,
		Standard:   policy.Standard,
		Violations: []Violation{},
	}
	if policy.Mode == ModeOff {
		return res
	}

	addViolation := func(rule, principle, field, detail string) {
		res.OK = false
		res.Violations = append(res.Violations, Violation{
			Rule:      rule,
			Principle: principle,
			Field:     field,
			Detail:    detail,
		})
	}

	// 1. Subject checks
	subjClean := FormatSubject(subject)
	subjProse := maskTechnicalSpans(subjClean)
	subjWords := countWords(subjProse)
	res.Stats.SubjectWords = subjWords
	if len(subjClean) > policy.MaxSubjectChars {
		addViolation("subject_too_long", "Findable", "subject",
			fmt.Sprintf("Subject has %d characters (limit: %d). Keep the subject short and direct.", len(subjClean), policy.MaxSubjectChars))
	}
	if subjWords > policy.MaxSubjectWords {
		addViolation("subject_too_many_words", "Findable", "subject",
			fmt.Sprintf("Subject has %d words (limit: %d). Use a short, clear subject.", subjWords, policy.MaxSubjectWords))
	}
	if hasNonEnglishScript(subjProse) {
		addViolation("non_english_script", "Understandable", "subject",
			"Write the subject in plain English (non-English script text is not allowed outside code spans).")
	}
	checkJargon(subjProse, "subject", addViolation)
	if hasShoutingRun(subjProse, 3) {
		addViolation("shouting", "Findable", "subject",
			"Avoid ALL-CAPS phrases in the subject. Use normal sentence case.")
	}

	// 2. Body checks (strip optional line-1 machine header first)
	bodyNorm := strings.ReplaceAll(body, "\r\n", "\n")
	if envelope.ParseLine(bodyNorm) != nil {
		if _, after, ok := strings.Cut(bodyNorm, "\n"); ok {
			bodyNorm = after
		} else {
			bodyNorm = ""
		}
	}
	bodyTrim := strings.TrimSpace(bodyNorm)
	if bodyTrim == "" {
		return res
	}

	// Raw JSON / XML / stack trace dump check
	if isRawDataDump(bodyTrim) {
		addViolation("raw_data_dump", "Relevant", "body",
			"Do not send raw JSON, XML, or stack traces as a message body. Write a short plain English summary and put structured data in refs[] or protocol_fields.")
		return res
	}

	// Extract prose outside fenced code blocks
	proseBlocks, hadCodeFence := extractProseBlocks(bodyTrim)
	if hadCodeFence && len(proseBlocks) == 0 {
		addViolation("code_without_summary", "Relevant", "body",
			"Add a short plain English summary before or after code blocks.")
		return res
	}

	for _, blk := range proseBlocks {
		masked := maskTechnicalSpans(blk.text)
		if hasNonEnglishScript(masked) {
			addViolation("non_english_script", "Understandable", "body",
				"Write agent messages in plain English (non-English script text is not allowed outside code spans).")
			break
		}
	}

	seenJargon := map[string]bool{}
	for _, blk := range proseBlocks {
		masked := maskTechnicalSpans(blk.text)
		checkJargonUnique(masked, "body", seenJargon, addViolation)

		if hasShoutingRun(masked, 4) {
			addViolation("shouting", "Findable", "body",
				"Avoid ALL-CAPS shouting in the body. Use normal sentence case.")
		}

		if !blk.isListItem {
			pw := countWords(masked)
			if pw > res.Stats.MaxParagraphWords {
				res.Stats.MaxParagraphWords = pw
			}
			if pw > policy.MaxParagraphWords {
				addViolation("paragraph_too_long", "Findable", "body",
					fmt.Sprintf("Paragraph has %d words (limit: %d words). Split it into short paragraphs or '-' bullet points.", pw, policy.MaxParagraphWords))
			}
		}

		for _, sent := range splitSentences(masked) {
			sw := countWords(sent)
			if sw == 0 {
				continue
			}
			res.Stats.SentenceCount++
			if sw > res.Stats.MaxSentenceWords {
				res.Stats.MaxSentenceWords = sw
			}
			if sw > policy.MaxSentenceWords {
				addViolation("sentence_too_long", "Understandable", "body",
					fmt.Sprintf("Sentence has %d words (limit: %d words). Split it into short, clear sentences.", sw, policy.MaxSentenceWords))
			}
		}
	}

	return res
}

type proseBlock struct {
	text       string
	isListItem bool
}

func parseFenceOpen(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceClose(trimmed string, openChar byte, openLen int) bool {
	if len(trimmed) < openLen || trimmed[0] != openChar {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == openChar {
		n++
	}
	return n >= openLen && strings.TrimSpace(trimmed[n:]) == ""
}

func extractProseBlocks(body string) ([]proseBlock, bool) {
	lines := strings.Split(body, "\n")
	var blocks []proseBlock
	var cur []string
	var fenceChar byte
	fenceLen := 0
	hadFence := false

	flushPara := func() {
		if len(cur) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(cur, " "))
		cur = cur[:0]
		if joined != "" {
			blocks = append(blocks, proseBlock{text: joined, isListItem: false})
		}
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if fenceLen > 0 {
			if isFenceClose(trimmed, fenceChar, fenceLen) {
				fenceChar = 0
				fenceLen = 0
			}
			continue
		}
		if ch, n, ok := parseFenceOpen(trimmed); ok {
			flushPara()
			fenceChar = ch
			fenceLen = n
			hadFence = true
			continue
		}
		if trimmed == "" {
			flushPara()
			continue
		}
		// Markdown headings count as short standalone lines
		if strings.HasPrefix(trimmed, "#") {
			flushPara()
			heading := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
			if heading != "" {
				blocks = append(blocks, proseBlock{text: heading, isListItem: true})
			}
			continue
		}
		// List items (`- `, `* `, `• `, `1. `) are checked individually so lists stay encouraged
		if reDashItem.MatchString(trimmed) || reAltBullet.MatchString(trimmed) {
			flushPara()
			item := reDashItem.ReplaceAllString(trimmed, "")
			if m := reAltBullet.FindStringSubmatch(trimmed); len(m) == 3 {
				item = m[2]
			}
			item = strings.TrimSpace(item)
			if item != "" {
				blocks = append(blocks, proseBlock{text: item, isListItem: true})
			}
			continue
		}
		cur = append(cur, trimmed)
	}
	flushPara()
	return blocks, hadFence
}

func isRawDataDump(trimmed string) bool {
	if (strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}")) ||
		(strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")) {
		var js any
		if json.Unmarshal([]byte(trimmed), &js) == nil {
			return true
		}
	}
	if reXMLDump.MatchString(trimmed) {
		return true
	}
	if reStackTrace.MatchString(trimmed) {
		return true
	}
	return false
}

func maskTechnicalSpans(s string) string {
	masked := reInlineCode.ReplaceAllString(s, "code")
	masked = reURL.ReplaceAllString(masked, "link")
	return masked
}

func hasNonEnglishScript(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) && !unicode.In(r, unicode.Latin) {
			return true
		}
	}
	return false
}

func checkJargon(s, field string, add func(rule, principle, field, detail string)) {
	seen := map[string]bool{}
	checkJargonUnique(s, field, seen, add)
}

func checkJargonUnique(s, field string, seen map[string]bool, add func(rule, principle, field, detail string)) {
	for _, jr := range jargonRules {
		m := jr.re.FindString(s)
		if m == "" {
			continue
		}
		key := strings.ToLower(m)
		if seen[key] {
			continue
		}
		seen[key] = true
		add("jargon", "Understandable", field,
			fmt.Sprintf("Replace %q with %q (use familiar, plain English words).", m, jr.replacement))
	}
}

func hasShoutingRun(s string, minRun int) bool {
	tokens := strings.Fields(s)
	run := 0
	for _, raw := range tokens {
		tok := strings.Trim(raw, `"'()[]{}.,;:!?—–-`)
		if tok == "" || reTicketToken.MatchString(tok) {
			run = 0
			continue
		}
		// Allow known bus markers such as TRIAGE-PROPOSAL / HANDOFF / BLOCKED
		if markers.Contains(markers.DefaultMarkers, tok) || markers.IsControl(tok) || markers.IsEnroll(tok) {
			run = 0
			continue
		}
		if reAllCapsWord.MatchString(tok) {
			run++
			if run >= minRun {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

var commonAbbrevs = map[string]bool{
	"e.g.": true,
	"i.e.": true,
	"etc.": true,
	"vs.":  true,
	"dr.":  true,
	"mr.":  true,
	"ms.":  true,
	"mrs.": true,
	"no.":  true,
	"fig.": true,
	"v.":   true,
}

func splitSentences(text string) []string {
	tokens := strings.Fields(text)
	if len(tokens) == 0 {
		return nil
	}
	var out []string
	var cur []string
	for _, tok := range tokens {
		cur = append(cur, tok)
		lower := strings.ToLower(strings.Trim(tok, `"'()[]`))
		if commonAbbrevs[lower] {
			continue
		}
		trimmed := strings.TrimRight(tok, `"'()[]`)
		if trimmed == "" {
			continue
		}
		last := trimmed[len(trimmed)-1]
		if last == '.' || last == '!' || last == '?' {
			// Skip bare abbreviations like "U.S." or single initials "A."
			if last == '.' && len(trimmed) == 2 && unicode.IsLetter(rune(trimmed[0])) {
				continue
			}
			out = append(out, strings.Join(cur, " "))
			cur = cur[:0]
		}
	}
	if len(cur) > 0 {
		out = append(out, strings.Join(cur, " "))
	}
	return out
}

func countWords(s string) int {
	n := 0
	for _, tok := range strings.Fields(s) {
		hasAlphaNum := false
		for _, r := range tok {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				hasAlphaNum = true
				break
			}
		}
		if hasAlphaNum {
			n++
		}
	}
	return n
}
