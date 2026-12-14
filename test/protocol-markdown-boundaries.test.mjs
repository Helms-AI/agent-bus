import assert from 'node:assert/strict';
import { test } from 'node:test';
import { extractProtocolYamlOrJson, INSTRUCTION_LIMIT, parseProtocolMarkdown, renderProtocolMarkdown, verifyProtocolMarkdownRoundTrip } from '../lib/protocol-markdown.mjs';

function rulesDocument(label, body) {
  return ['# Review', '', 'Keep progress updates clear.', '', '## Agent Bus rules', '', `~~~${label}`, body, '~~~'].join('\n');
}

test('unlabeled Markdown rules infer JSON or YAML and preserve the typed bundle', () => {
  const formats = [
    ['json', '{"id":"review-rules","allow_other_markers":false,"fields":{"count":{"type":"integer","enum":[0,2]}}}'],
    ['yaml', 'id: review-rules\nallow_other_markers: false\nfields:\n  count: {type: integer, enum: [0, 2]}'],
  ];
  const results = formats.map(([format, body]) => {
    const parsed = parseProtocolMarkdown(rulesDocument('', body));
    assert.equal(parsed.format, format);
    assert.equal(parsed.has_rules_block, true);
    assert.equal(parsed.bundle.id, 'review-rules');
    assert.equal(parsed.bundle.allow_other_markers, false);
    assert.deepEqual(parsed.bundle.fields.count.enum, [0, 2]);
    assert.equal(parsed.bundle.instructions, '# Review\n\nKeep progress updates clear.');
    assert.equal(parsed.digest, parseProtocolMarkdown(rulesDocument(format, body)).digest);
    return parsed;
  });
  assert.deepEqual(results[0].bundle, results[1].bundle);
  assert.equal(results[0].digest, results[1].digest);
});

test('a malformed unlabeled rules fence returns a structured validation error', () => {
  for (const body of ['{broken', '[]', '- unexpected', 'fields:\n\tcount: integer']) {
    assert.throws(() => parseProtocolMarkdown(rulesDocument('', body)), { code: 'invalid_protocol' });
  }
});

test('Markdown backups preserve verified revision metadata and allow a rules-only export', () => {
  const parsed = parseProtocolMarkdown(rulesDocument('json', '{"id":"review-rules"}'));
  const { bundle, digest } = parsed;
  const revision = 'a'.repeat(64);
  const head = { bundle, digest, revision, sequence: 7, actor: 'reviewer', at: '2026-06-01T00:00:00Z' };
  const { markdown } = renderProtocolMarkdown(head);
  const restored = verifyProtocolMarkdownRoundTrip(bundle, markdown);
  assert.equal(restored.ok, true);
  assert.deepEqual(restored.restored, bundle);
  assert.equal(restored.digest, digest);
  for (const name of ['revision', 'sequence', 'digest']) {
    assert.equal(restored.backup[name], head[name]);
  }
  assert.equal(restored.backup.published_by, head.actor);
  assert.equal(restored.backup.published_at, head.at);
  const noBackup = parseProtocolMarkdown(renderProtocolMarkdown(head, { includeBackup: false }).markdown);
  assert.equal(noBackup.backup, null);
  assert.deepEqual(noBackup.bundle, bundle);
});

test('the protocol instruction limit uses UTF-8 bytes after rules extraction', () => {
  const accepted = 'é'.repeat(INSTRUCTION_LIMIT / 2);
  assert.equal(parseProtocolMarkdown(accepted, { title: 'Review' }).instructions_bytes, INSTRUCTION_LIMIT);
  assert.throws(() => parseProtocolMarkdown(accepted + 'é', { title: 'Review' }), {
    code: 'invalid_protocol', message: /bytes after the rules block is removed/,
  });
});

test('YAML rules preserve quoted values, typed sequences, and nested marker fields', () => {
  const yaml = [
    '# A comment before the mapping',
    "'id': yaml-review # A trailing comment",
    'capabilities:',
    '  - message-rules-v1',
    '  - routes-v1',
    'routes: [nats]',
    'fields:',
    '  "decision":',
    "    type: string",
    "    enum: [\"yes # confirmed\", 'needs owner''s review']",
    '  count: {type: integer, enum: [-1, 0, 2]}',
    'rules:',
    '  PROGRESS:',
    '    needs: ack',
    '    required:',
    '      - body',
    '      - fields.count',
  ].join('\n');
  const { bundle } = parseProtocolMarkdown(rulesDocument('yaml', yaml));
  assert.equal(bundle.id, 'yaml-review');
  assert.deepEqual(bundle.routes, ['nats']);
  assert.deepEqual(bundle.fields.decision.enum, ['yes # confirmed', "needs owner's review"]);
  assert.deepEqual(bundle.fields.count.enum, [-1, 0, 2]);
  assert.equal(bundle.rules.PROGRESS.needs, 'ack');
  assert.deepEqual(bundle.rules.PROGRESS.required, ['body', 'fields.count']);
});

test('YAML rules report invalid flow values and ambiguous nested entries', () => {
  for (const input of [
    'routes: [nats,,local]',
    'fields: {count}',
    'fields: {count: [0, 1}',
    'id: review\n  routes: [nats]',
    'fields:\n  count:\n    type: [integer',
  ]) {
    assert.throws(() => parseProtocolMarkdown(rulesDocument('yaml', input)), { code: 'invalid_protocol' });
  }
});

test('source provenance stays in backup metadata and can be supplied when restoring a bundle', () => {
  const source = { type: 'git', ref: 'docs/protocol.md', version: 'revision-7', title: 'Review rules' };
  const original = parseProtocolMarkdown(rulesDocument('json', '{"id":"review-rules"}'), { source });
  const { markdown } = renderProtocolMarkdown(original.bundle);
  const parsed = parseProtocolMarkdown(markdown);
  assert.deepEqual(parsed.backup.imported_from, source);
  assert.equal(parsed.bundle.source, undefined);
  const restored = parseProtocolMarkdown(markdown, { source: parsed.backup.imported_from });
  assert.deepEqual(restored.bundle.source, source);
  assert.equal(restored.digest, original.digest);
  assert.throws(() => parseProtocolMarkdown(markdown, { source: { ...source, version: 0 } }), {
    code: 'invalid_protocol', message: /source version/,
  });
});

test('rules fences preserve adjacent instructions and reject duplicate sections', () => {
  const source = [
    '# Review', '', '## Team guidance', '', 'Leave room for questions.', '',
    '~~~agent-bus-protocol', '{"id":"review-rules"}', '~~~', '',
    '## Follow-up', '', 'Check unresolved replies.',
  ].join('\n');
  const { bundle } = parseProtocolMarkdown(source);
  assert.equal(bundle.id, 'review-rules');
  assert.match(bundle.instructions, /## Team guidance\n\nLeave room for questions\./);
  assert.match(bundle.instructions, /## Follow-up\n\nCheck unresolved replies\./);
  assert.doesNotMatch(bundle.instructions, /agent-bus-protocol/);
  assert.throws(() => parseProtocolMarkdown(source + '\n\n' + rulesDocument('json', '{}')), {
    code: 'invalid_protocol', message: /more than one Agent Bus rules block/,
  });
  assert.throws(() => parseProtocolMarkdown(source + '\n\n## Agent Bus backup\n\n## Agent Bus backup'), {
    code: 'invalid_protocol', message: /more than one Agent Bus backup section/,
  });
});

test('exports normalize line endings and reject edits that change instructions', () => {
  const { bundle } = parseProtocolMarkdown('\uFEFF# Review\r\n\r\nTrack unresolved replies.\r\n');
  const exported = renderProtocolMarkdown(bundle, { title: '  Review backup  ' });
  assert.equal(exported.title, 'Review backup');
  assert.equal(exported.markdown.includes('\r'), false);
  assert.match(exported.markdown, /Track unresolved replies\./);
  for (const tampered of [
    exported.markdown.replace('Track unresolved replies.', 'Close all replies.'),
    exported.markdown.replace('"allow_other_markers": true', '"allow_other_markers": ['),
  ]) {
    assert.throws(() => verifyProtocolMarkdownRoundTrip(bundle, tampered, { title: exported.title }), {
      code: 'invalid_protocol', message: /read back unchanged/,
    });
  }
  assert.throws(() => renderProtocolMarkdown(null), { code: 'usage', message: /protocol bundle/ });
  assert.throws(() => renderProtocolMarkdown({ ...bundle, title: '' }), { code: 'usage', message: /protocol title/ });
  assert.throws(() => verifyProtocolMarkdownRoundTrip(null, exported.markdown), {
    code: 'usage', message: /protocol bundle/,
  });
  assert.throws(() => verifyProtocolMarkdownRoundTrip(bundle, null), {
    code: 'usage', message: /document body/,
  });
});

test('backup extraction preserves lists of nested metadata across YAML formats', () => {
  const source = [
    '# Review',
    '',
    '## Agent Bus backup',
    '',
    '~~~yaml',
    'changes:',
    '  - actor: reviewer',
    '    decision: approved',
    '  - detail:',
    '      count: 2',
    '    actor: peer',
    '  - reference:',
    '  -',
    '    message: summary',
    '  -',
    'unused:',
    '~~~',
    '',
    '## Next step',
    'Track open questions.',
  ].join('\n');
  const extracted = extractProtocolYamlOrJson(source);
  assert.deepEqual(extracted.backup, {
    changes: [
      { actor: 'reviewer', decision: 'approved' },
      { detail: { count: 2 }, actor: 'peer' },
      { reference: null },
      { message: 'summary' },
      null,
    ],
    unused: {},
  });
  assert.equal(extracted.instructions, '# Review\n\n## Next step\nTrack open questions.');
  const jsonInYaml = extractProtocolYamlOrJson('# Review\n\n## Agent Bus backup\n\n~~~yml\n{"sequence":7}\n~~~');
  assert.deepEqual(jsonInYaml.backup, { sequence: 7 });
  assert.throws(() => parseProtocolMarkdown(rulesDocument('json', '{"title":"Override"}')), {
    code: 'invalid_protocol', message: /may only set/,
  });
});

test('protocol scanning ignores headings and shorter closing fences inside code samples', () => {
  const example = [
    '~~~~text',
    '## Agent Bus backup',
    '## Agent Bus rules',
    '~~~yaml',
    'id: not-active',
    '~~~~ with trailing text',
    '~~~~',
  ].join('\n');
  const source = ['# Review', '', example, '', '## Agent Bus rules', '', '~~~json', '{"id":"active-rules"}', '~~~'].join('\n');
  const result = parseProtocolMarkdown(source);
  assert.equal(result.bundle.id, 'active-rules');
  assert.equal(result.backup, null);
  assert.equal(result.bundle.instructions, '# Review\n\n' + example);
});

test('non-Latin titles fall back to an explicit bundle ID or a legacy source ID', () => {
  const source = { page_id: '127', page_version: 3, title: '審査' };
  const legacy = parseProtocolMarkdown('審査の手順。', { title: '審査', source });
  assert.equal(legacy.bundle.id, 'source-127');
  assert.deepEqual(legacy.bundle.source, source);
  assert.equal(parseProtocolMarkdown('審査の手順。', { title: '審査' }).bundle.id, 'protocol');
  assert.equal(parseProtocolMarkdown('審査の手順。', { title: '審査', bundleId: 'review' }).bundle.id, 'review');
});
