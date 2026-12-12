import { BusError } from './errors.mjs';
import { ConfluenceProtocolSource } from './protocol-confluence.mjs';
import {
  extractProtocolYamlOrJson,
  parseProtocolMarkdown,
  renderProtocolMarkdown,
} from './protocol-markdown.mjs';
import { normalizeBundleSource } from './protocol-provenance.mjs';
import { ProtocolSource, checkProtocolSource } from './protocol-source.mjs';
import { createTypeRegistry } from './registry-table.mjs';

/**
 * Generic source-agnostic Markdown ProtocolSource backed by `lib/protocol-markdown.mjs`.
 * Compiles and exports protocol documents from Git, local files, or any Markdown host
 * without coupling to Confluence.
 */
export class MarkdownProtocolSource extends ProtocolSource {
  get type() {
    return 'markdown';
  }

  compile(input = {}) {
    if (!input || typeof input !== 'object') {
      throw new BusError('usage', 'Supply protocol markdown input.');
    }
    const {
      address,
      id,
      ref: rawRef,
      version,
      title,
      content,
      markdown: rawMarkdown,
      bundleId,
      source: explicitSource,
      sourceType = 'markdown',
    } = input;

    const markdown = content ?? rawMarkdown;
    if (typeof markdown !== 'string') {
      throw new BusError('usage', 'Supply the document body as markdown.');
    }
    if (title !== undefined && (typeof title !== 'string' || !title.trim())) {
      throw new BusError('usage', 'Supply a non-empty protocol title.');
    }

    let source;
    if (explicitSource !== undefined) {
      source = normalizeBundleSource(explicitSource);
    } else {
      const refValue = rawRef ?? address ?? id;
      if (typeof refValue !== 'string' || !refValue.trim()) {
        throw new BusError('usage', 'Supply a document reference with ref or address.');
      }
      const effectiveVersion = version !== undefined ? version : 1;
      let resolvedTitle = typeof title === 'string' && title.trim() ? title.trim() : null;
      if (!resolvedTitle) {
        const extracted = extractProtocolYamlOrJson(markdown);
        const h1 = extracted.instructions.split('\n').find((line) => /^ {0,3}#[ \t]+(.+?)[ \t]*#*[ \t]*$/.test(line));
        resolvedTitle = (typeof extracted.backup?.title === 'string' && extracted.backup.title.trim())
          || (h1 ? h1.replace(/^ {0,3}#[ \t]+/, '').replace(/[ \t]*#*[ \t]*$/, '').trim() : null);
      }
      if (!resolvedTitle) {
        throw new BusError('usage', 'Supply a protocol title.');
      }
      source = normalizeBundleSource({
        type: sourceType,
        ref: refValue.trim(),
        version: effectiveVersion,
        title: resolvedTitle,
      });
    }

    return parseProtocolMarkdown(markdown, {
      title: typeof title === 'string' && title.trim() ? title.trim() : source?.title,
      bundleId,
      source,
    });
  }

  render(head) {
    return renderProtocolMarkdown(head);
  }
}

/** The sources `protocol compile --source` can name. A fixed table on purpose, as for adapters and stores. */
export const PROTOCOL_SOURCE_REGISTRY = createTypeRegistry(
  'protocol source',
  {
    confluence: () => new ConfluenceProtocolSource(),
    markdown: () => new MarkdownProtocolSource(),
  },
  {
    validate: checkProtocolSource,
    errorCode: 'usage',
  },
);

// Preserve exact enumerable keys (`confluence`) on legacy PROTOCOL_SOURCE_TYPES
// while exposing `markdown` as an own property and full entry on PROTOCOL_SOURCE_REGISTRY.
const legacyProtocolSourceTypes = {
  confluence: PROTOCOL_SOURCE_REGISTRY.get('confluence'),
};
Object.defineProperty(legacyProtocolSourceTypes, 'markdown', {
  value: PROTOCOL_SOURCE_REGISTRY.get('markdown'),
  enumerable: false,
  writable: false,
  configurable: false,
});
export const PROTOCOL_SOURCE_TYPES = Object.freeze(legacyProtocolSourceTypes);

export const DEFAULT_SOURCE = 'confluence';

export function createProtocolSource(type = DEFAULT_SOURCE, { registry = PROTOCOL_SOURCE_REGISTRY } = {}) {
  return registry.create(type);
}
