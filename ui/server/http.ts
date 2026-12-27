import { wakeView } from './wake.js';
import http, { type IncomingMessage, type ServerResponse } from 'node:http';
import fs from 'node:fs';
import path from 'node:path';
import type { ActionError } from './actions.js';
import { resolveRequestOperator, type UiConfig } from './config.js';
import type { NamespaceBridges } from './namespaces.js';
import { scrubText } from './scrub.js';

/**
 * The ONLY server file permitted to import node:http.
 * Enforces request size limits, security headers, static asset serving,
 * server-side mode & operator attribution, and SSE streaming.
 */

const MIME_TYPES: Readonly<Record<string, string>> = {
  '.html': 'text/html; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.js': 'application/javascript; charset=utf-8',
  '.mjs': 'application/javascript; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.woff2': 'font/woff2',
  '.png': 'image/png',
};

const MAX_BODY_BYTES = 256 * 1024;

function readJsonBody(req: IncomingMessage): Promise<Record<string, unknown>> {
  return new Promise((resolve, reject) => {
    let raw = '';
    let size = 0;
    req.setEncoding('utf8');
    req.on('data', (chunk: string) => {
      size += Buffer.byteLength(chunk, 'utf8');
      if (size > MAX_BODY_BYTES) {
        reject(Object.assign(new Error('Request payload exceeds 256 KiB'), { statusCode: 413, code: 'payload_too_large' }));
        req.destroy();
        return;
      }
      raw += chunk;
    });
    req.on('end', () => {
      if (!raw.trim()) {
        resolve({});
        return;
      }
      try {
        const parsed: unknown = JSON.parse(raw);
        if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
          reject(Object.assign(new Error('JSON object body expected'), { statusCode: 400, code: 'invalid_json' }));
          return;
        }
        resolve(parsed as Record<string, unknown>);
      } catch {
        reject(Object.assign(new Error('Invalid JSON body'), { statusCode: 400, code: 'invalid_json' }));
      }
    });
    req.on('error', reject);
  });
}

function sendJson(res: ServerResponse, status: number, payload: unknown): void {
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'Cache-Control': 'no-store',
    'X-Content-Type-Options': 'nosniff',
  });
  res.end(JSON.stringify(payload));
}

function serveStatic(res: ServerResponse, publicDir: string, pathname: string): void {
  const rel = pathname === '/' ? 'index.html' : pathname.replace(/^\/+/, '');
  const resolved = path.resolve(publicDir, rel);
  const rootPrefix = publicDir.endsWith(path.sep) ? publicDir : publicDir + path.sep;
  if (resolved !== publicDir && !resolved.startsWith(rootPrefix)) {
    res.writeHead(403, { 'Content-Type': 'text/plain; charset=utf-8' });
    res.end('Forbidden');
    return;
  }
  if (!fs.existsSync(resolved) || !fs.statSync(resolved).isFile()) {
    res.writeHead(404, { 'Content-Type': 'text/plain; charset=utf-8' });
    res.end('Not found');
    return;
  }
  const ext = path.extname(resolved).toLowerCase();
  const isHashedAsset = rel.startsWith('assets/');
  res.writeHead(200, {
    'Content-Type': MIME_TYPES[ext] ?? 'application/octet-stream',
    'Cache-Control': isHashedAsset ? 'public, max-age=31536000, immutable' : 'no-store',
    'X-Content-Type-Options': 'nosniff',
  });
  fs.createReadStream(resolved).pipe(res);
}

export function createUiHttpServer(config: UiConfig, bridges: NamespaceBridges): http.Server {
  return http.createServer(async (req, res) => {
    try {
      // Never normalize a malformed connection path into a default action.
      const target = req.url ?? '/';
      const url = new URL(target, 'http://127.0.0.1');
      if (!target.startsWith('/') || target.startsWith('//') || target.split('?', 1)[0] !== url.pathname) {
        return sendJson(res, 400, { ok: false, code: 'invalid_path', error: 'Invalid request path' });
      }
      const operator = resolveRequestOperator(config, req.headers);
      if (req.method === 'GET' && url.pathname === '/api/namespaces') {
        return sendJson(res, 200, bridges.directory(operator));
      }
      const scoped = /^\/api\/namespaces\/([^/]+)\/(.+)$/.exec(url.pathname);
      const facade = bridges.get(scoped?.[1]);
      if (!facade || (!scoped && url.pathname.startsWith('/api/namespaces/'))) {
        return sendJson(res, 404, { ok: false, code: 'unknown_namespace', error: 'Unknown connection' });
      }
      const pathname = scoped ? '/api/' + scoped[2] : url.pathname;
      if(scoped && pathname==='/api/seen' && req.method==='POST'){
        if(req.headers['x-message-read']!=='1' || req.headers.origin!=='http://'+req.headers.host ||
          !/^(localhost|127[.]0[.]0[.]1|\[::1\])(:\d+)?$/.test(req.headers.host ?? ''))return sendJson(res,403,null);
        const payload=await readJsonBody(req);
        const id=payload['id'];
        if(typeof id!=='string'||!await facade.recordRead(id,operator))return sendJson(res,403,null);
        return sendJson(res,200,{ok:true});
      }
      if (scoped && pathname === '/api/wake'  && (req.method === 'GET' || req.method === 'POST')) {
        const write = req.method === 'POST';
        if (write && (req.headers['x-wake-preferences'] !== '1' || req.headers.origin !== 'http://' + req.headers.host ||
          !/^(localhost|127[.]0[.]0[.]1|\[::1\])(:\d+)?$/.test(req.headers.host ?? ''))) {
          return sendJson(res,403,null);
        }
        const prefs=write ? await readJsonBody(req) : undefined;
        const namespace=facade.getSnapshot(operator).status.namespace ?? null;
        try {
          const view=wakeView(config,operator,scoped[1]!,namespace,prefs);
          return sendJson(res,write && !view ? 403 : 200,view);
        }catch{return sendJson(res,503,null);}
      }
      if (req.method === 'GET' && pathname === '/api/health') {
        const health = facade.getHealth();
        return sendJson(res, health.ok ? 200 : 503, health);
      }

      if (req.method === 'GET' && (pathname === '/api/snapshot' || pathname === '/api/state')) {
        return sendJson(res, 200, facade.getSnapshot(operator));
      }

      if (req.method === 'GET' && pathname === '/api/doctor') {
        const offline = url.searchParams.get('offline') === '1';
        const report = await facade.runDoctor(offline);
        return sendJson(res, 200, report);
      }

      if (req.method === 'GET' && pathname === '/api/config') {
        const rows = await facade.getConfigExplain();
        return sendJson(res, 200, { rows });
      }

      if (req.method === 'GET' && pathname === '/api/grants') {
        const topology = await facade.getNatsTopology();
        return sendJson(res, 200, topology);
      }

      if (req.method === 'GET' && pathname === '/api/rooms/archived') {
        const rooms = await facade.getArchivedRooms();
        return sendJson(res, 200, { rooms });
      }

      const extMatch = req.method === 'GET' ? /^\/api\/extensions\/([^/]+)\/detail$/.exec(pathname) : null;
      if (extMatch && extMatch[1]) {
        const detail = await facade.getExtensionDetail(decodeURIComponent(extMatch[1]));
        return sendJson(res, 200, detail);
      }

      const extLogsMatch = req.method === 'GET' ? /^\/api\/extensions\/([^/]+)\/logs$/.exec(pathname) : null;
      if (extLogsMatch && extLogsMatch[1]) {
        const logs = await facade.getExtensionLogs(decodeURIComponent(extLogsMatch[1]));
        return sendJson(res, 200, logs);
      }

      if (req.method === 'GET' && pathname === '/api/events') {
        const lastHeader = req.headers['last-event-id'];
        const lastRaw = Array.isArray(lastHeader) ? lastHeader[0] : lastHeader;
        const lastId = Number(lastRaw ?? url.searchParams.get('lastEventId') ?? 0) || 0;
        const streamMode = url.searchParams.get('mode') === 'snapshot' ? 'snapshot' : 'delta';
        res.writeHead(200, {
          'Content-Type': 'text/event-stream; charset=utf-8',
          'Cache-Control': 'no-cache, no-transform',
          Connection: 'keep-alive',
          'X-Accel-Buffering': 'no',
        });
        res.write('retry: 1500\n\n');
        const unsub = facade.subscribeEvents(res, lastId, operator, streamMode);
        res.once('close', unsub);
        return;
      }

      const actionMatch = req.method === 'POST' ? /^\/api\/actions\/([^/]+)$/.exec(pathname) : null;
      if (actionMatch && actionMatch[1]) {
        const actionName = decodeURIComponent(actionMatch[1]);
        const body = await readJsonBody(req);
        // Security boundary: ignore any client-supplied operator handle in body.
        const result = await facade.executeAction(actionName, body, operator);
        return sendJson(res, 200, { ok: true, result });
      }

      if (req.method === 'GET' || req.method === 'HEAD') {
        if (pathname.startsWith('/api/')) {
          return sendJson(res, 404, { ok: false, code: 'unknown_endpoint', error: 'Unknown API endpoint' });
        }
        return serveStatic(res, config.publicDir, pathname);
      }

      return sendJson(res, 405, { ok: false, code: 'method_not_allowed', error: 'Method not allowed' });
    } catch (err: unknown) {
      if (err instanceof URIError) {
        return sendJson(res, 400, { ok: false, code: 'invalid_path', error: 'Invalid request path' });
      }
      const ae = err as Partial<ActionError>;
      const status = typeof ae.statusCode === 'number' ? ae.statusCode : 500;
      const code = typeof ae.code === 'string' ? ae.code : 'internal_error';
      const message = scrubText(err instanceof Error ? err.message : String(err));
      return sendJson(res, status, { ok: false, code, error: message });
    }
  });
}
