import { BusError } from './errors.mjs';
import { validateBundle, checkCapabilities, protocolCapabilities } from './protocol-bundle.mjs';
import { canonical, hash } from './protocol-keys.mjs';
import { normalizeBundleSource } from './protocol-provenance.mjs';
import { UNSAFE_KEYS, isPlainObject } from './util.mjs';

export { normalizeBundleSource };

/**
 * Source-agnostic Protocol Markdown Codec.
 *
 * Parses and renders markdown documents containing fenced `Agent Bus rules`
 * (JSON or YAML) and `Agent Bus backup` metadata sections without coupling to
 * any specific document host (Confluence, Git, local Markdown, Notion, HTTP).
 */

export const INSTRUCTION_LIMIT = 96 * 1024;
export const RULE_KEYS = Object.freeze(['id', 'allow_other_markers', 'capabilities', 'fields', 'rules', 'routes']);

const HEADING = /^ {0,3}(#{1,6})[ \t]+(.*?)[ \t]*#*[ \t]*$/;
const FENCE = /^ {0,3}(`{3,}|~{3,})[ \t]*([^`]*)$/;
const RULES_HEADING = /^agent[ -]?bus[ -]?(protocol[ -]?)?rules$/i;
const BACKUP_HEADING = /^agent[ -]?bus[ -]?backup$/i;
const RULES_INFO = 'agent-bus-protocol';
const UNSAFE_SET = new Set(UNSAFE_KEYS);

const invalid = (message) => {
  throw new BusError('invalid_protocol', message);
};

const usage = (message) => {
  throw new BusError('usage', message);
};

function slug(text) {
  return String(text)
    .toLowerCase()
    .normalize('NFKD')
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 60)
    .replace(/-+$/, '');
}

/** @import { LegacyConfluenceSource, ProtocolSourceProvenance } from 'agent-bus/protocol' */
/** @param {ProtocolSourceProvenance | undefined} source @returns {source is LegacyConfluenceSource} */
function isLegacyConfluenceSource(source) {
  return Boolean(source && !Object.hasOwn(source, 'type') && Object.hasOwn(source, 'page_id'));
}

// ---------- Markdown scanner ----------

function scanFences(lines) {
  const blocks = [];
  let heading = '';
  let headingLine = -1;
  let open = null;
  lines.forEach((line, index) => {
    if (open) {
      const close = line.match(FENCE);
      if (close && close[1][0] === open.mark[0] && close[1].length >= open.mark.length && !close[2].trim()) {
        open.end = index;
        blocks.push(open);
        open = null;
      }
      return;
    }
    const fence = line.match(FENCE);
    if (fence) {
      open = { start: index, mark: fence[1], info: fence[2].trim(), heading, headingLine };
      return;
    }
    const h = line.match(HEADING);
    if (h) {
      heading = h[2].trim();
      headingLine = index;
    }
  });
  return blocks;
}

function cut(lines, from, to) {
  const before = lines.slice(0, from);
  const after = lines.slice(to);
  while (before.length && !before.at(-1).trim()) before.pop();
  while (after.length && !after[0].trim()) after.shift();
  return before.length && after.length ? [...before, '', ...after] : [...before, ...after];
}

function headingsOutsideFences(lines) {
  const found = [];
  let open = null;
  lines.forEach((line, index) => {
    const fence = line.match(FENCE);
    if (open) {
      if (fence && fence[1][0] === open[0] && fence[1].length >= open.length && !fence[2].trim()) open = null;
      return;
    }
    if (fence) {
      open = fence[1];
      return;
    }
    const h = line.match(HEADING);
    if (h) found.push({ index, level: h[1].length, text: h[2].trim() });
  });
  return found;
}

// ---------- Zero-dependency strict YAML subset parser ----------

function stripYamlComment(line) {
  let quote = null;
  for (let i = 0; i < line.length; i++) {
    const ch = line[i];
    if (quote === '"') {
      if (ch === '\\') {
        i++;
      } else if (ch === '"') {
        quote = null;
      }
      continue;
    }
    if (quote === "'") {
      if (ch === "'" && line[i + 1] === "'") {
        i++;
      } else if (ch === "'") {
        quote = null;
      }
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
    } else if (ch === '#' && (i === 0 || /\s/.test(line[i - 1]))) {
      return line.slice(0, i);
    }
  }
  return line;
}

function splitFlow(inner) {
  const parts = [];
  let start = 0;
  let depth = 0;
  let quote = null;
  for (let i = 0; i < inner.length; i++) {
    const ch = inner[i];
    if (quote === '"') {
      if (ch === '\\') i++;
      else if (ch === '"') quote = null;
      continue;
    }
    if (quote === "'") {
      if (ch === "'" && inner[i + 1] === "'") i++;
      else if (ch === "'") quote = null;
      continue;
    }
    if (ch === '"' || ch === "'") quote = ch;
    else if (ch === '[' || ch === '{') depth++;
    else if (ch === ']' || ch === '}') depth--;
    else if (ch === ',' && depth === 0) {
      parts.push(inner.slice(start, i));
      start = i + 1;
    }
  }
  if (quote || depth !== 0) throw new Error('unterminated flow collection');
  const tail = inner.slice(start);
  if (tail.trim() || parts.length) parts.push(tail);
  return parts;
}

function findUnquotedColon(text) {
  let quote = null;
  let depth = 0;
  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (quote === '"') {
      if (ch === '\\') i++;
      else if (ch === '"') quote = null;
      continue;
    }
    if (quote === "'") {
      if (ch === "'" && text[i + 1] === "'") i++;
      else if (ch === "'") quote = null;
      continue;
    }
    if (ch === '"' || ch === "'") quote = ch;
    else if (ch === '[' || ch === '{') depth++;
    else if (ch === ']' || ch === '}') depth--;
    else if (ch === ':' && depth === 0 && (i + 1 === text.length || /\s/.test(text[i + 1]))) {
      return i;
    }
  }
  return -1;
}

function parseYamlScalar(raw) {
  const s = raw.trim();
  if (!s || s === 'null' || s === '~') return null;
  if (s === 'true') return true;
  if (s === 'false') return false;
  if (/^-?(?:0|[1-9]\d*)$/.test(s)) {
    const n = Number(s);
    if (Number.isSafeInteger(n)) return n;
  }
  if (s.startsWith('"') && s.endsWith('"') && s.length >= 2) {
    return JSON.parse(s);
  }
  if (s.startsWith("'") && s.endsWith("'") && s.length >= 2) {
    return s.slice(1, -1).replace(/''/g, "'");
  }
  if (s.startsWith('[') && s.endsWith(']')) {
    const inner = s.slice(1, -1).trim();
    if (!inner) return [];
    return splitFlow(inner).map((item) => {
      if (!item.trim()) throw new Error('empty item in flow list');
      return parseYamlScalar(item);
    });
  }
  if (s.startsWith('{') && s.endsWith('}')) {
    const inner = s.slice(1, -1).trim();
    if (!inner) return {};
    const out = {};
    for (const pair of splitFlow(inner)) {
      const idx = findUnquotedColon(pair);
      if (idx <= 0) throw new Error('invalid flow mapping entry');
      const key = parseYamlKey(pair.slice(0, idx));
      if (UNSAFE_SET.has(key)) throw new Error(`unsafe key ${key}`);
      out[key] = parseYamlScalar(pair.slice(idx + 1));
    }
    return out;
  }
  if (s.startsWith('[') || s.startsWith('{') || s.startsWith('"') || s.startsWith("'")) {
    throw new Error('unterminated YAML value');
  }
  return s;
}

function parseYamlKey(raw) {
  const trimmed = raw.trim();
  if (!trimmed) throw new Error('empty key');
  if (trimmed.startsWith('"') && trimmed.endsWith('"') && trimmed.length >= 2) {
    const val = JSON.parse(trimmed);
    if (typeof val !== 'string') throw new Error('non-string key');
    return val;
  }
  if (trimmed.startsWith("'") && trimmed.endsWith("'") && trimmed.length >= 2) {
    return trimmed.slice(1, -1).replace(/''/g, "'");
  }
  return trimmed;
}

function parseSimpleYaml(source) {
  const rawLines = source.split('\n');
  const tokens = [];
  for (const rawLine of rawLines) {
    const withoutComment = stripYamlComment(rawLine).replace(/[ \t]+$/, '');
    if (!withoutComment.trim()) continue;
    const indentMatch = withoutComment.match(/^( *)/);
    const indent = indentMatch[1].length;
    if (withoutComment.slice(0, indent + 1).includes('\t')) {
      throw new Error('tabs are not allowed for YAML indentation');
    }
    tokens.push({ indent, text: withoutComment.slice(indent) });
  }
  if (!tokens.length) return {};

  let pos = 0;

  function parseBlock(minIndent) {
    if (pos >= tokens.length) return null;
    const cur = tokens[pos];
    if (cur.indent < minIndent) return null;
    if (cur.text === '-' || cur.text.startsWith('- ')) {
      return parseSequence(cur.indent);
    }
    return parseMapping(cur.indent);
  }

  function parseSequence(indent) {
    const list = [];
    while (pos < tokens.length && tokens[pos].indent === indent) {
      const line = tokens[pos].text;
      if (line !== '-' && !line.startsWith('- ')) break;
      pos++;
      const rest = line.length > 1 ? line.slice(2).trim() : '';
      if (!rest) {
        if (pos < tokens.length && tokens[pos].indent > indent) {
          list.push(parseBlock(tokens[pos].indent));
        } else {
          list.push(null);
        }
      } else {
        const colon = findUnquotedColon(rest);
        if (colon > 0 && !rest.startsWith('{') && !rest.startsWith('[') && !rest.startsWith('"') && !rest.startsWith("'")) {
          const obj = {};
          const key = parseYamlKey(rest.slice(0, colon));
          if (UNSAFE_SET.has(key)) throw new Error(`unsafe key ${key}`);
          const after = rest.slice(colon + 1).trim();
          const itemIndent = indent + 2;
          if (after) {
            obj[key] = parseYamlScalar(after);
          } else if (pos < tokens.length && tokens[pos].indent > itemIndent) {
            obj[key] = parseBlock(tokens[pos].indent);
          } else {
            obj[key] = null;
          }
          if (pos < tokens.length && tokens[pos].indent >= itemIndent) {
            const extra = parseMapping(tokens[pos].indent);
            Object.assign(obj, extra);
          }
          list.push(obj);
        } else {
          list.push(parseYamlScalar(rest));
        }
      }
    }
    return list;
  }

  function parseMapping(indent) {
    const obj = {};
    while (pos < tokens.length && tokens[pos].indent === indent) {
      const line = tokens[pos].text;
      if (line === '-' || line.startsWith('- ')) break;
      const colon = findUnquotedColon(line);
      if (colon <= 0) throw new Error(`expected key: value at "${line}"`);
      const key = parseYamlKey(line.slice(0, colon));
      if (UNSAFE_SET.has(key)) throw new Error(`unsafe key ${key}`);
      const rest = line.slice(colon + 1).trim();
      pos++;
      if (rest) {
        obj[key] = parseYamlScalar(rest);
      } else if (pos < tokens.length && tokens[pos].indent > indent) {
        obj[key] = parseBlock(tokens[pos].indent);
      } else {
        obj[key] = {};
      }
    }
    return obj;
  }

  const result = parseBlock(tokens[0].indent);
  if (pos !== tokens.length) throw new Error('unexpected trailing YAML indentation');
  return result;
}

function parseRulesBlock(body, tag, label) {
  const lower = (tag ?? '').toLowerCase();
  const trimmed = body.trim();

  if (lower === 'json') {
    let parsed;
    try {
      parsed = JSON.parse(body);
    } catch {
      invalid(`The ${label} is not valid JSON.`);
    }
    if (!isPlainObject(parsed)) invalid(`The ${label} must be a JSON object.`);
    return { value: parsed, format: 'json' };
  }

  if (lower === 'yaml' || lower === 'yml') {
    if (trimmed.startsWith('{') || trimmed.startsWith('[')) {
      try {
        const parsed = JSON.parse(trimmed);
        if (!isPlainObject(parsed)) invalid(`The ${label} must be a mapping object.`);
        return { value: parsed, format: 'yaml' };
      } catch (err) {
        if (err instanceof BusError) throw err;
      }
    }
    let parsed;
    try {
      parsed = parseSimpleYaml(body);
    } catch {
      invalid(`The ${label} is not valid YAML.`);
    }
    if (!isPlainObject(parsed)) invalid(`The ${label} must be a YAML mapping object.`);
    return { value: parsed, format: 'yaml' };
  }

  // `agent-bus-protocol` or untagged fence: try JSON first, fall back to YAML unless it starts like JSON
  try {
    const parsed = JSON.parse(body);
    if (!isPlainObject(parsed)) invalid(`The ${label} must be a JSON object.`);
    return { value: parsed, format: 'json' };
  } catch (err) {
    if (err instanceof BusError) throw err;
    if (!trimmed || trimmed.startsWith('{') || trimmed.startsWith('[')) {
      invalid(`The ${label} is not valid JSON.`);
    }
  }
  let parsed;
  try {
    parsed = parseSimpleYaml(body);
  } catch {
    invalid(`The ${label} is not valid JSON or YAML.`);
  }
  if (!isPlainObject(parsed)) invalid(`The ${label} must be an object.`);
  return { value: parsed, format: 'yaml' };
}

function extractBackup(lines) {
  const heads = headingsOutsideFences(lines);
  const marks = heads.filter((h) => BACKUP_HEADING.test(h.text));
  if (marks.length > 1) invalid('The document has more than one Agent Bus backup section. Keep one.');
  if (!marks.length) return { backup: null, lines };
  const [mark] = marks;
  const next = heads.find((h) => h.index > mark.index && h.level <= mark.level);
  const end = next ? next.index : lines.length;
  const section = lines.slice(mark.index + 1, end);
  const block = scanFences(section).find((b) => /^(json|yaml|yml)?$/i.test(b.info.split(/\s+/)[0]));
  let backup = {};
  if (block) {
    const tag = block.info.split(/\s+/)[0];
    const body = section.slice(block.start + 1, block.end).join('\n');
    backup = parseRulesBlock(body, tag || 'json', 'Agent Bus backup block').value;
  }
  return { backup, lines: cut(lines, mark.index, end) };
}

function extractRules(lines) {
  const candidates = scanFences(lines).filter((b) => {
    const tag = b.info.split(/\s+/)[0];
    return tag === RULES_INFO || (RULES_HEADING.test(b.heading) && /^(json|yaml|yml)?$/i.test(tag));
  });
  if (candidates.length > 1) invalid('The document has more than one Agent Bus rules block. Keep one.');
  const block = candidates[0];
  if (!block) return { rules: {}, lines, has_rules_block: false, format: null };
  const tag = block.info.split(/\s+/)[0];
  const body = lines.slice(block.start + 1, block.end).join('\n');
  const { value: parsed, format } = parseRulesBlock(body, tag, 'Agent Bus rules block');
  for (const key of Object.keys(parsed)) {
    if (!RULE_KEYS.includes(key)) {
      invalid(`The Agent Bus rules block may only set ${RULE_KEYS.join(', ')}. Found ${key}.`);
    }
  }
  let from = block.start;
  const before = lines.slice(block.headingLine + 1, block.start);
  if (block.headingLine >= 0 && RULES_HEADING.test(block.heading) && before.every((l) => !l.trim())) {
    from = block.headingLine;
  }
  return { rules: parsed, lines: cut(lines, from, block.end + 1), has_rules_block: true, format };
}

/**
 * Extract the Agent Bus rules block (JSON or YAML), optional backup metadata block,
 * and clean prose instructions from a markdown document.
 */
export function extractProtocolYamlOrJson(markdown) {
  if (typeof markdown !== 'string') usage('Supply the document body as markdown.');
  const text = markdown.replace(/^\uFEFF/, '').replace(/\r\n?/g, '\n');
  const stripped = extractBackup(text.split('\n'));
  const extracted = extractRules(stripped.lines);
  const instructions = extracted.lines.join('\n').trim();
  const instructions_bytes = Buffer.byteLength(instructions);
  return {
    rules: extracted.rules,
    backup: stripped.backup,
    instructions,
    instructions_bytes,
    has_rules_block: extracted.has_rules_block,
    format: extracted.format,
  };
}

/**
 * Parse a markdown protocol document into a validated protocol bundle, digest,
 * and extraction metadata. Supports both legacy Confluence and generic source provenance.
 */
export function parseProtocolMarkdown(markdown, { title, bundleId, source } = {}) {
  const extracted = extractProtocolYamlOrJson(markdown);
  if (extracted.instructions_bytes > INSTRUCTION_LIMIT) {
    invalid(
      `The document text is ${extracted.instructions_bytes} bytes after the rules block is removed. The limit is ${INSTRUCTION_LIMIT}.`,
    );
  }
  const firstHeading = headingsOutsideFences(extracted.instructions.split('\n')).find((h) => h.level === 1)?.text;
  const rawTitle =
    (typeof extracted.backup?.title === 'string' && extracted.backup.title.trim())
    || (typeof title === 'string' && title.trim())
    || firstHeading;
  if (!rawTitle) usage('Supply a protocol title.');

  const rules = extracted.rules;
  const normalizedSource = normalizeBundleSource(source);
  const fallbackId = slug(rawTitle) || (isLegacyConfluenceSource(normalizedSource) ? `source-${normalizedSource.page_id}` : 'protocol');
  const id = bundleId ?? rules.id ?? fallbackId;

  const core = {
    schema: 1,
    id,
    title: rawTitle,
    instructions: extracted.instructions,
    capabilities: rules.capabilities ?? protocolCapabilities,
    allow_other_markers: rules.allow_other_markers ?? true,
    fields: rules.fields ?? {},
    rules: rules.rules ?? {},
    ...(rules.routes !== undefined ? { routes: rules.routes } : {}),
    ...(isLegacyConfluenceSource(normalizedSource) ? { source: normalizedSource } : {}),
  };
  const validated = validateBundle(core);
  checkCapabilities(validated);

  const bundle =
    normalizedSource !== undefined && !isLegacyConfluenceSource(normalizedSource)
      ? { ...validated, source: normalizedSource }
      : validated;

  return {
    bundle,
    digest: hash(canonical(bundle)),
    backup: extracted.backup,
    has_rules_block: extracted.has_rules_block,
    rule_count: Object.keys(bundle.rules).length,
    instructions_bytes: extracted.instructions_bytes,
    format: extracted.format,
  };
}

const fenceFor = (text) => '`'.repeat(Math.max(3, ...[...text.matchAll(/`+/g)].map((m) => m[0].length + 1)));

function jsonBlock(value) {
  const body = JSON.stringify(value, null, 2);
  const f = fenceFor(body);
  return `${f}json\n${body}\n${f}`;
}

function normalizePlainText(text) {
  return String(text ?? '').replace(/\r\n?/g, '\n').trim();
}

/**
 * Verify that `markdown` parses back into an identical protocol bundle (ignoring source provenance).
 * Throws `BusError('invalid_protocol', ...)` when the markdown cannot round-trip cleanly.
 */
export function verifyProtocolMarkdownRoundTrip(bundle, markdown, { title, source } = {}) {
  if (!bundle || typeof bundle !== 'object') usage('Supply a protocol bundle to verify.');
  const effectiveTitle = typeof title === 'string' && title.trim() ? title.trim() : bundle.title;
  const effectiveSource = source !== undefined ? normalizeBundleSource(source) : bundle.source;
  const unreadable = () =>
    invalid(
      'This protocol cannot be exported as markdown and read back unchanged. Its instructions may contain a heading named "Agent Bus rules" or "Agent Bus backup".',
    );

  let parsed;
  try {
    parsed = parseProtocolMarkdown(markdown, { title: effectiveTitle, source: effectiveSource });
  } catch (err) {
    if (err?.code === 'invalid_protocol') unreadable();
    throw err;
  }

  const { source: _origSource, ...origRest } = bundle;
  const { source: _restoredSource, ...restoredRest } = parsed.bundle;
  const expected = canonical({
    ...origRest,
    title: effectiveTitle,
    instructions: normalizePlainText(origRest.instructions),
  });
  const actual = canonical({
    ...restoredRest,
    instructions: normalizePlainText(restoredRest.instructions),
  });
  if (expected !== actual) unreadable();
  return { ok: true, restored: parsed.bundle, backup: parsed.backup, digest: parsed.digest };
}

/**
 * Render a protocol bundle (or registry head `{ bundle, revision, sequence, digest, actor, at }`)
 * as canonical source-agnostic markdown with fenced rules and backup sections.
 */
export function renderProtocolMarkdown(
  bundleOrHead,
  { title, source, revision, sequence, digest, actor, at, includeBackup = true, verify = true } = {},
) {
  const isHead = Boolean(bundleOrHead && typeof bundleOrHead === 'object' && !bundleOrHead.schema && bundleOrHead.bundle);
  const bundle = isHead ? bundleOrHead.bundle : bundleOrHead;
  if (!bundle || typeof bundle !== 'object') usage('Supply a protocol bundle to render.');

  const effectiveTitle = typeof title === 'string' && title.trim() ? title.trim() : bundle.title;
  if (typeof effectiveTitle !== 'string' || !effectiveTitle.trim()) usage('Supply a protocol title.');

  const effectiveSource = source !== undefined ? normalizeBundleSource(source) : (bundle.source !== undefined ? normalizeBundleSource(bundle.source) : undefined);
  const effectiveRevision = revision ?? (isHead ? bundleOrHead.revision : null) ?? null;
  const effectiveSequence = sequence ?? (isHead ? bundleOrHead.sequence : null) ?? null;
  const effectiveDigest = digest ?? (isHead ? bundleOrHead.digest : null) ?? hash(canonical(bundle));
  const effectiveActor = actor ?? (isHead ? bundleOrHead.actor : null) ?? null;
  const effectiveAt = at ?? (isHead ? bundleOrHead.at : null) ?? null;

  const rules = {
    id: bundle.id,
    allow_other_markers: bundle.allow_other_markers,
    capabilities: bundle.capabilities,
    fields: bundle.fields,
    rules: bundle.rules,
    ...(bundle.routes !== undefined ? { routes: bundle.routes } : {}),
  };

  const parts = [
    normalizePlainText(bundle.instructions),
    '## Agent Bus rules',
    jsonBlock(rules),
  ];

  if (includeBackup) {
    const meta = {
      title: effectiveTitle,
      revision: effectiveRevision,
      sequence: effectiveSequence,
      digest: effectiveDigest,
      published_by: effectiveActor,
      published_at: effectiveAt,
      ...(effectiveSource ? { imported_from: effectiveSource } : {}),
    };
    parts.push(
      '## Agent Bus backup',
      'This document is a copy of the active Agent Bus protocol. The registry is the source of truth. Do not edit this copy: publish a new revision instead.',
      jsonBlock(meta),
    );
  }

  const markdown = parts.filter((part) => part !== '').join('\n\n') + '\n';
  if (verify) {
    verifyProtocolMarkdownRoundTrip(bundle, markdown, { title: effectiveTitle, source: effectiveSource });
  }

  return {
    markdown,
    title: effectiveTitle,
    revision: effectiveRevision,
    sequence: effectiveSequence,
    digest: effectiveDigest,
    bytes: Buffer.byteLength(markdown),
  };
}
