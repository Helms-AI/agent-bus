package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"golang.org/x/text/unicode/norm"
)

const InstructionLimit = 98304 // 96 KiB

// RuleKeys lists the only fields configurable from a markdown/Confluence rules block.
var RuleKeys = []string{"id", "allow_other_markers", "capabilities", "fields", "rules", "routes"}

var (
	spacePagesPathRe  = regexp.MustCompile(`/wiki/spaces/[^/]+/pages/([0-9]+)(?:/|$)`)
	altPagesPathRe    = regexp.MustCompile(`/pages/([0-9]+)(?:/|$)`)
	shortLinkPathRe   = regexp.MustCompile(`/wiki/x/`)
	yamlKeyValLineRe  = regexp.MustCompile(`^([A-Za-z0-9_.-]+):(.*)$`)
	slugCollapseRe    = regexp.MustCompile(`[^a-z0-9.-]+`)
	fenceOpenRe       = regexp.MustCompile("^(`{3,}|~{3,})\\s*(.*)$")
	rulesHeadingRe    = regexp.MustCompile(`^(#{1,6})\s+Agent Bus rules\s*$`)
	backupHeadingRe   = regexp.MustCompile(`^(#{1,6})\s+Agent Bus backup\s*$`)
)

// MarkdownCompileResult holds the compiled Bundle and metadata extracted from Markdown.
type MarkdownCompileResult struct {
	Bundle            *Bundle        `json:"bundle"`
	Digest            string         `json:"digest"`
	Backup            map[string]any `json:"backup"`
	HasRulesBlock     bool           `json:"has_rules_block"`
	RuleCount         int            `json:"rule_count"`
	InstructionsBytes int            `json:"instructions_bytes"`
	Format            string         `json:"format,omitempty"`
}

// MarkdownCompileOptions parameterizes ParseProtocolMarkdown.
type MarkdownCompileOptions struct {
	Title    string
	BundleID string
	Source   map[string]any
}

// RenderedPage describes a rendered backup page / document.
type RenderedPage struct {
	Markdown string `json:"markdown"`
	Revision string `json:"revision"`
	Sequence int    `json:"sequence"`
	Digest   string `json:"digest"`
	Title    string `json:"title"`
	Bytes    int    `json:"bytes"`
}

// ConfluenceTarget identifies a parsed Confluence page target.
type ConfluenceTarget struct {
	PageID string `json:"page_id"`
	URL    string `json:"url"`
}

// ConfluenceCompileOptions parameterizes CompileConfluencePage.
type ConfluenceCompileOptions struct {
	URL         string
	PageID      string
	PageVersion int
	Title       string
	BundleID    string
	Markdown    string
}

type fencedBlock struct {
	startLine int
	endLine   int
	fenceChar byte
	fenceLen  int
	info      string
	body      string
}

// ParseProtocolMarkdown extracts rules + backup blocks and compiles prose instructions into a validated Bundle.
func ParseProtocolMarkdown(markdown string, opts MarkdownCompileOptions) (*MarkdownCompileResult, error) {
	if strings.TrimSpace(opts.Title) == "" {
		return nil, errors.New("usage", "protocol compile requires non-empty --title")
	}
	normMD := strings.ReplaceAll(markdown, "\r\n", "\n")
	normMD = strings.ReplaceAll(normMD, "\r", "\n")
	if len(normMD) > InstructionLimit {
		return nil, errors.New("invalid_protocol", fmt.Sprintf("Markdown exceeds limit (%d > limit is %d)", len(normMD), InstructionLimit))
	}

	lines := strings.Split(normMD, "\n")
	blocks := scanTopLevelFences(lines)

	var rulesBlocks []fencedBlock
	var backupBlock *fencedBlock
	removeRanges := [][2]int{}

	for _, blk := range blocks {
		infoTok := strings.Fields(blk.info)
		lang := ""
		if len(infoTok) > 0 {
			lang = strings.ToLower(infoTok[0])
		}
		if lang == "agent-bus-protocol" {
			rulesBlocks = append(rulesBlocks, blk)
			start := findSectionHeadingStart(lines, blk.startLine, rulesHeadingRe)
			removeRanges = append(removeRanges, [2]int{start, blk.endLine})
			continue
		}
		if headingStart := findSectionHeadingStart(lines, blk.startLine, rulesHeadingRe); headingStart < blk.startLine {
			rulesBlocks = append(rulesBlocks, blk)
			removeRanges = append(removeRanges, [2]int{headingStart, blk.endLine})
			continue
		}
		if headingStart := findSectionHeadingStart(lines, blk.startLine, backupHeadingRe); headingStart < blk.startLine {
			blkCopy := blk
			backupBlock = &blkCopy
			removeRanges = append(removeRanges, [2]int{headingStart, blk.endLine})
		}
	}

	if len(rulesBlocks) > 1 {
		return nil, errors.New("invalid_protocol", "Document contains more than one Agent Bus rules block")
	}

	rawRuleConfig := map[string]any{}
	format := ""
	hasRules := len(rulesBlocks) == 1
	if hasRules {
		blk := rulesBlocks[0]
		parsed, fmtUsed, err := parseRulesPayload(blk.body, blk.info)
		if err != nil {
			return nil, err
		}
		format = fmtUsed
		for k, v := range parsed {
			if !slices.Contains(RuleKeys, k) {
				return nil, errors.New("invalid_protocol", fmt.Sprintf("Rules block may only set %s. Found %s", strings.Join(RuleKeys, ", "), k))
			}
			rawRuleConfig[k] = v
		}
	}

	var backup map[string]any
	if backupBlock != nil {
		dec, err := canonical.DecodeRaw([]byte(strings.TrimSpace(backupBlock.body)))
		if err != nil {
			return nil, errors.New("invalid_protocol", "Agent Bus backup block is not valid JSON")
		}
		if m, ok := dec.(map[string]any); ok {
			backup = canonical.DropUnsafeKeys(m).(map[string]any)
		}
	}

	instructions := stripLineRanges(lines, removeRanges)
	if len(instructions) > InstructionLimit {
		return nil, errors.New("invalid_protocol", fmt.Sprintf("Instructions exceed limit (%d > limit is %d)", len(instructions), InstructionLimit))
	}

	id := opts.BundleID
	if id == "" {
		if rid, ok := rawRuleConfig["id"].(string); ok && rid != "" {
			id = rid
		}
	}
	if id == "" {
		id = slugifyBundleID(opts.Title)
	}

	bundleMap := map[string]any{
		"schema":              1,
		"id":                  id,
		"title":               opts.Title,
		"instructions":        instructions,
		"allow_other_markers": true,
		"capabilities":        []any{"message-rules-v1", "instructions-v1", "machine-lines-v1", "routes-v1"},
		"fields":              map[string]any{},
		"rules":               map[string]any{},
	}
	for _, k := range []string{"allow_other_markers", "capabilities", "fields", "rules", "routes"} {
		if v, exists := rawRuleConfig[k]; exists {
			bundleMap[k] = v
		}
	}
	if opts.Source != nil {
		bundleMap["source"] = opts.Source
	}

	bundle, err := ValidateBundle(bundleMap)
	if err != nil {
		return nil, err
	}
	if err := CheckCapabilities(bundle); err != nil {
		return nil, err
	}
	digest, err := bundle.Digest()
	if err != nil {
		return nil, err
	}

	return &MarkdownCompileResult{
		Bundle:            bundle,
		Digest:            digest,
		Backup:            backup,
		HasRulesBlock:     hasRules,
		RuleCount:         len(bundle.Rules),
		InstructionsBytes: len(bundle.Instructions),
		Format:            format,
	}, nil
}

func scanTopLevelFences(lines []string) []fencedBlock {
	var blocks []fencedBlock
	var active *fencedBlock
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		m := fenceOpenRe.FindStringSubmatch(trimmed)
		if active == nil {
			if len(m) == 3 {
				active = &fencedBlock{
					startLine: i,
					fenceChar: m[1][0],
					fenceLen:  len(m[1]),
					info:      strings.TrimSpace(m[2]),
				}
			}
			continue
		}
		if len(m) == 3 && m[1][0] == active.fenceChar && len(m[1]) >= active.fenceLen && strings.TrimSpace(m[2]) == "" {
			active.endLine = i
			active.body = strings.Join(lines[active.startLine+1:i], "\n")
			blocks = append(blocks, *active)
			active = nil
		}
	}
	return blocks
}

func findSectionHeadingStart(lines []string, blockStart int, headingRe *regexp.Regexp) int {
	for i := blockStart - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			continue
		}
		if headingRe.MatchString(t) {
			return i
		}
		// Backup heading has a descriptive paragraph immediately between heading and fence.
		if headingRe == backupHeadingRe && !strings.HasPrefix(t, "#") && !strings.HasPrefix(t, "```") && !strings.HasPrefix(t, "~~~") {
			continue
		}
		break
	}
	return blockStart
}

func stripLineRanges(lines []string, ranges [][2]int) string {
	skip := make([]bool, len(lines))
	for _, r := range ranges {
		for i := r[0]; i <= r[1] && i < len(lines); i++ {
			skip[i] = true
		}
	}
	kept := make([]string, 0, len(lines))
	for i, line := range lines {
		if !skip[i] {
			kept = append(kept, line)
		}
	}
	joined := strings.Join(kept, "\n")
	// Collapse gaps of 3+ newlines created by removing sections to at most "\n\n", preserving prose gaps when unchanged.
	for strings.Contains(joined, "\n\n\n") && len(ranges) > 0 {
		joined = strings.ReplaceAll(joined, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(joined)
}

func parseRulesPayload(body, info string) (map[string]any, string, error) {
	trimmed := strings.TrimSpace(body)
	infoLower := ""
	if parts := strings.Fields(info); len(parts) > 0 {
		infoLower = strings.ToLower(parts[0])
	}
	if infoLower == "yaml" || infoLower == "yml" {
		m, err := parseStrictYAMLSubset(trimmed)
		if err != nil {
			return nil, "", err
		}
		return m, "yaml", nil
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") || infoLower == "json" {
		dec, err := canonical.DecodeRaw([]byte(trimmed))
		if err != nil {
			return nil, "", errors.New("invalid_protocol", "Rules block is not valid JSON")
		}
		m, ok := dec.(map[string]any)
		if !ok || m == nil {
			return nil, "", errors.New("invalid_protocol", "Rules block must be a JSON object")
		}
		return normalizeYAMLNumbers(canonical.DropUnsafeKeys(m)).(map[string]any), "json", nil
	}
	m, err := parseStrictYAMLSubset(trimmed)
	if err != nil {
		return nil, "", err
	}
	return m, "yaml", nil
}

func normalizeYAMLNumbers(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = normalizeYAMLNumbers(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, val := range tv {
			out[i] = normalizeYAMLNumbers(val)
		}
		return out
	case json.Number:
		if f, err := tv.Float64(); err == nil {
			return f
		}
		return tv.String()
	default:
		return tv
	}
}

type yamlLine struct {
	indent int
	text   string
}

func parseStrictYAMLSubset(input string) (map[string]any, error) {
	if strings.TrimSpace(input) == "" {
		return map[string]any{}, nil
	}
	rawLines := strings.Split(strings.ReplaceAll(input, "\r\n", "\n"), "\n")
	var lines []yamlLine
	for _, raw := range rawLines {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		noComment := stripYAMLComment(raw)
		if strings.TrimSpace(noComment) == "" {
			continue
		}
		if strings.HasPrefix(noComment, "\t") {
			return nil, errors.New("invalid_protocol", "Tabs are not supported in protocol YAML")
		}
		indent := 0
		for indent < len(noComment) && noComment[indent] == ' ' {
			indent++
		}
		t := strings.TrimSpace(noComment)
		if strings.HasPrefix(t, "&") || strings.HasPrefix(t, "*") || strings.HasPrefix(t, "!") {
			return nil, errors.New("invalid_protocol", "Unsupported YAML anchor, alias, or tag")
		}
		lines = append(lines, yamlLine{indent: indent, text: t})
	}
	if len(lines) == 0 {
		return map[string]any{}, nil
	}
	val, nextIdx, err := parseYAMLNode(lines, 0, lines[0].indent)
	if err != nil {
		return nil, err
	}
	if nextIdx != len(lines) {
		return nil, errors.New("invalid_protocol", "Unexpected trailing lines in protocol YAML")
	}
	m, ok := val.(map[string]any)
	if !ok {
		return nil, errors.New("invalid_protocol", "Rules YAML must parse to an object")
	}
	return m, nil
}

func stripYAMLComment(s string) string {
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '"' && !inSingle && (i == 0 || s[i-1] != '\\') {
			inDouble = !inDouble
		} else if c == '#' && !inSingle && !inDouble {
			if i == 0 || s[i-1] == ' ' || s[i-1] == '\t' {
				return strings.TrimRight(s[:i], " ")
			}
		}
	}
	return s
}

func parseYAMLNode(lines []yamlLine, idx int, expectedIndent int) (any, int, error) {
	if idx >= len(lines) {
		return nil, idx, nil
	}
	if strings.HasPrefix(lines[idx].text, "- ") || lines[idx].text == "-" {
		return parseYAMLSeq(lines, idx, expectedIndent)
	}
	return parseYAMLMap(lines, idx, expectedIndent)
}

func parseYAMLSeq(lines []yamlLine, idx int, baseIndent int) ([]any, int, error) {
	out := []any{}
	for idx < len(lines) {
		cur := lines[idx]
		if cur.indent < baseIndent {
			break
		}
		if cur.indent != baseIndent || (!strings.HasPrefix(cur.text, "- ") && cur.text != "-") {
			break
		}
		rest := strings.TrimSpace(strings.TrimPrefix(cur.text, "-"))
		if rest == "" {
			idx++
			if idx < len(lines) && lines[idx].indent > baseIndent {
				sub, nextIdx, err := parseYAMLNode(lines, idx, lines[idx].indent)
				if err != nil {
					return nil, idx, err
				}
				out = append(out, sub)
				idx = nextIdx
			} else {
				out = append(out, nil)
			}
			continue
		}
		if m := yamlKeyValLineRe.FindStringSubmatch(rest); len(m) == 3 && !strings.HasPrefix(rest, `"`) && !strings.HasPrefix(rest, `'`) {
			// List element containing inline/nested map entries.
			itemMap := map[string]any{}
			vPart := strings.TrimSpace(m[2])
			idx++
			if vPart == "" {
				if idx < len(lines) && lines[idx].indent > baseIndent {
					sub, nextIdx, err := parseYAMLNode(lines, idx, lines[idx].indent)
					if err != nil {
						return nil, idx, err
					}
					itemMap[m[1]] = sub
					idx = nextIdx
				} else {
					itemMap[m[1]] = nil
				}
			} else {
				val, err := parseYAMLScalarOrFlow(vPart)
				if err != nil {
					return nil, idx, err
				}
				itemMap[m[1]] = val
			}
			out = append(out, itemMap)
			continue
		}
		val, err := parseYAMLScalarOrFlow(rest)
		if err != nil {
			return nil, idx, err
		}
		out = append(out, val)
		idx++
	}
	return out, idx, nil
}

func parseYAMLMap(lines []yamlLine, idx int, baseIndent int) (map[string]any, int, error) {
	out := map[string]any{}
	for idx < len(lines) {
		cur := lines[idx]
		if cur.indent < baseIndent {
			break
		}
		if cur.indent > baseIndent {
			return nil, idx, errors.New("invalid_protocol", fmt.Sprintf("Unexpected YAML indentation near %q", cur.text))
		}
		if strings.HasPrefix(cur.text, "- ") {
			break
		}
		m := yamlKeyValLineRe.FindStringSubmatch(cur.text)
		if len(m) != 3 {
			return nil, idx, errors.New("invalid_protocol", fmt.Sprintf("Invalid YAML mapping line %q", cur.text))
		}
		key := strings.Trim(m[1], `"'`)
		valStr := strings.TrimSpace(m[2])
		idx++
		if valStr == "" {
			if idx < len(lines) && lines[idx].indent > baseIndent {
				sub, nextIdx, err := parseYAMLNode(lines, idx, lines[idx].indent)
				if err != nil {
					return nil, idx, err
				}
				out[key] = sub
				idx = nextIdx
			} else {
				out[key] = map[string]any{}
			}
			continue
		}
		val, err := parseYAMLScalarOrFlow(valStr)
		if err != nil {
			return nil, idx, err
		}
		out[key] = val
	}
	return out, idx, nil
}

func parseYAMLScalarOrFlow(s string) (any, error) {
	if s == "" || s == "null" || s == "~" {
		return nil, nil
	}
	if s == "true" {
		return true, nil
	}
	if s == "false" {
		return false, nil
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		if inner == "" {
			return []any{}, nil
		}
		items := splitYAMLFlow(inner)
		out := make([]any, 0, len(items))
		for _, item := range items {
			v, err := parseYAMLScalarOrFlow(strings.TrimSpace(item))
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		out := map[string]any{}
		if inner == "" {
			return out, nil
		}
		for _, item := range splitYAMLFlow(inner) {
			k, v, ok := strings.Cut(item, ":")
			if !ok {
				return nil, errors.New("invalid_protocol", "Invalid inline YAML map entry")
			}
			parsed, err := parseYAMLScalarOrFlow(strings.TrimSpace(v))
			if err != nil {
				return nil, err
			}
			out[strings.Trim(strings.TrimSpace(k), `"'`)] = parsed
		}
		return out, nil
	}
	if (strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`)) || (strings.HasPrefix(s, `'`) && strings.HasSuffix(s, `'`)) {
		if strings.HasPrefix(s, `'`) {
			return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), nil
		}
		var unquoted string
		if err := json.Unmarshal([]byte(s), &unquoted); err == nil {
			return unquoted, nil
		}
		return s[1 : len(s)-1], nil
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return float64(i), nil
	}
	return s, nil
}

func splitYAMLFlow(s string) []string {
	var parts []string
	var cur strings.Builder
	depth, inSingle, inDouble := 0, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '"' && !inSingle && (i == 0 || s[i-1] != '\\') {
			inDouble = !inDouble
		} else if !inSingle && !inDouble {
			switch c {
			case '[', '{':
				depth++
			case ']', '}':
				if depth > 0 {
					depth--
				}
			case ',':
				if depth == 0 {
					parts = append(parts, cur.String())
					cur.Reset()
					continue
				}
			}
		}
		cur.WriteByte(c)
	}
	parts = append(parts, cur.String())
	return parts
}

func slugifyBundleID(title string) string {
	nfd := norm.NFD.String(strings.ToLower(strings.TrimSpace(title)))
	var b strings.Builder
	for _, r := range nfd {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(r)
	}
	s := slugCollapseRe.ReplaceAllString(b.String(), "-")
	s = strings.Trim(s, ".-")
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	if len(s) > 64 {
		s = strings.Trim(s[:64], ".-")
	}
	if s == "" || !bundleIDRe.MatchString(s) {
		return "protocol"
	}
	return s
}

func renderPrettyRulesJSON(b *Bundle) string {
	pairs := []struct {
		key string
		val any
	}{
		{"id", b.ID},
		{"allow_other_markers", b.AllowOtherMarkers},
		{"capabilities", b.Capabilities},
		{"fields", renderFieldsOrdered(b)},
		{"rules", renderRulesOrdered(b)},
	}
	if len(b.Routes) > 0 {
		pairs = append(pairs, struct {
			key string
			val any
		}{"routes", b.Routes})
	}
	return marshalOrderedPrettyJSON(pairs)
}

func renderFieldsOrdered(b *Bundle) any {
	return b.Fields
}

func renderRulesOrdered(b *Bundle) any {
	return b.Rules
}

func marshalOrderedPrettyJSON(pairs []struct {
	key string
	val any
}) string {
	var buf bytes.Buffer
	buf.WriteString("{\n")
	for i, p := range pairs {
		valBytes, _ := marshalPrettyNoEscape(p.val, "  ")
		buf.WriteString("  ")
		kBytes, _ := canonical.Bytes(p.key, false)
		buf.Write(kBytes)
		buf.WriteString(": ")
		buf.Write(valBytes)
		if i < len(pairs)-1 {
			buf.WriteByte(',')
		}
		buf.WriteByte('\n')
	}
	buf.WriteByte('}')
	return buf.String()
}

func marshalPrettyNoEscape(v any, prefix string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent(prefix, "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// RenderProtocolMarkdown renders an active activation into a standalone Markdown backup document.
func RenderProtocolMarkdown(head *ActivationRecord) *RenderedPage {
	return renderProtocolDoc(head, "This document is a copy of the active Agent Bus protocol. The registry is the source of truth. Do not edit this copy: publish a new revision instead.")
}

// RenderProtocolPage renders an active activation into a Confluence backup page.
func RenderProtocolPage(head *ActivationRecord) *RenderedPage {
	return renderProtocolDoc(head, "This page is a copy of the active Agent Bus protocol. The registry is the source of truth. Do not edit this page: publish a new revision instead.")
}

func renderProtocolDoc(head *ActivationRecord, notice string) *RenderedPage {
	b := head.Bundle
	var sections []string
	if strings.TrimSpace(b.Instructions) != "" {
		sections = append(sections, strings.TrimSpace(b.Instructions))
	}

	rulesJSON := renderPrettyRulesJSON(b)
	sections = append(sections, "## Agent Bus rules\n\n```json\n"+rulesJSON+"\n```")

	backupPairs := []struct {
		key string
		val any
	}{
		{"title", b.Title},
		{"revision", head.Revision},
		{"sequence", head.Sequence},
		{"digest", head.Digest},
		{"published_by", head.Actor},
		{"published_at", head.At},
	}
	if b.Source != nil {
		backupPairs = append(backupPairs, struct {
			key string
			val any
		}{"imported_from", b.Source})
	}
	backupJSON := marshalOrderedPrettyJSON(backupPairs)
	sections = append(sections, "## Agent Bus backup\n\n"+notice+"\n\n```json\n"+backupJSON+"\n```")

	md := strings.Join(sections, "\n\n") + "\n"
	return &RenderedPage{
		Markdown: md,
		Revision: head.Revision,
		Sequence: head.Sequence,
		Digest:   head.Digest,
		Title:    b.Title,
		Bytes:    len(md),
	}
}

// ParseConfluenceURL validates a Confluence page URL and extracts its numeric page_id.
func ParseConfluenceURL(rawURL string, pageID ...string) (*ConfluenceTarget, error) {
	if strings.TrimSpace(rawURL) == "" {
		return nil, errors.New("usage", "protocol compile requires --url")
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, errors.New("usage", fmt.Sprintf("%q is not a valid URL", rawURL))
	}
	if u.Scheme != "https" {
		return nil, errors.New("usage", "Confluence URL must use https")
	}
	if u.User != nil {
		return nil, errors.New("usage", "Confluence URL may not embed credentials")
	}
	if shortLinkPathRe.MatchString(u.Path) {
		if len(pageID) > 0 && pageID[0] != "" {
			if !digitsRe.MatchString(pageID[0]) {
				return nil, errors.New("usage", "Invalid --page-id")
			}
			return &ConfluenceTarget{PageID: pageID[0], URL: rawURL}, nil
		}
		return nil, errors.New("usage", "Pass --page-id with a short Confluence link")
	}

	extracted := u.Query().Get("pageId")
	if extracted == "" {
		if m := spacePagesPathRe.FindStringSubmatch(u.Path); len(m) == 2 {
			extracted = m[1]
		} else if m := altPagesPathRe.FindStringSubmatch(u.Path); len(m) == 2 {
			extracted = m[1]
		}
	}
	if extracted == "" || !digitsRe.MatchString(extracted) {
		if len(pageID) > 0 && digitsRe.MatchString(pageID[0]) {
			extracted = pageID[0]
		} else {
			return nil, errors.New("usage", "Confluence URL must contain a numeric page id or --page-id")
		}
	}
	if len(pageID) > 0 && pageID[0] != "" && pageID[0] != extracted {
		return nil, errors.New("usage", fmt.Sprintf("--page-id %s does not match URL page id %s", pageID[0], extracted))
	}
	return &ConfluenceTarget{PageID: extracted, URL: rawURL}, nil
}

// CompileConfluencePage compiles Markdown + Confluence provenance metadata into a Bundle.
func CompileConfluencePage(opts ConfluenceCompileOptions) (*MarkdownCompileResult, error) {
	target, err := ParseConfluenceURL(opts.URL, opts.PageID)
	if err != nil {
		return nil, err
	}
	if opts.PageVersion < 1 {
		return nil, errors.New("usage", "protocol compile requires positive --page-version")
	}
	if strings.TrimSpace(opts.Title) == "" {
		return nil, errors.New("usage", "protocol compile requires non-empty --title")
	}
	return ParseProtocolMarkdown(opts.Markdown, MarkdownCompileOptions{
		Title:    opts.Title,
		BundleID: opts.BundleID,
		Source: map[string]any{
			"page_id":      target.PageID,
			"page_version": float64(opts.PageVersion),
			"title":        opts.Title,
		},
	})
}
