// Created by "reqtape cloudflare init". It passes every request to the site
// unchanged and keeps an encrypted copy of those that fail with a server error.
// Nothing in this project is secret: the key that decrypts the copies and the
// token that downloads them are in .reqtape/cloudflare.json on your machine.

const maxBody = 1 << 20; // larger request bodies are not copied
const sameEvery = 60_000; // ms between copies of the same failure
const perMinute = 10; // KV allows 1,000 writes a day on the free plan
const prefix = '/__reqtape/captures';

// Answers that Cloudflare gives without reaching the app.
const notTheApp = new Set([521, 522, 523, 525, 526, 530]);

// Kept per running copy of this Worker, so the limits are approximate.
const seen = new Map();
let recent = [];

export default {
  async fetch(request, env, ctx) {
    const url = new URL(request.url);
    if (url.pathname === prefix || url.pathname.startsWith(prefix + '/')) {
      if (await authorized(request, env)) return download(url, env);
    }

    const time = new Date();
    let body = null;
    let complete = true;
    if (request.body) {
      const length = Number(request.headers.get('content-length') ?? NaN);
      if (length <= maxBody) {
        body = await request.arrayBuffer();
        request = new Request(request, { body });
      } else {
        complete = false;
      }
    }
    // An error here is not caught: retrying could run the request twice.
    const response = await fetch(request);
    if (response.status >= 500 && !notTheApp.has(response.status) && wanted(request.method, url.pathname, response.status)) {
      const head = {
        time: time.toISOString(), method: request.method, uri: url.pathname + url.search, host: url.host,
        headers: [...request.headers], status: response.status, complete,
      };
      ctx.waitUntil(save(env, time, head, body).catch((e) => console.error('reqtape:', e.message)));
    }
    return response;
  },
};

function wanted(method, path, status) {
  const now = Date.now();
  const key = `${method} ${path} ${status}`;
  recent = recent.filter((t) => now - t < 60_000);
  if (now - (seen.get(key) ?? -Infinity) < sameEvery || recent.length >= perMinute) return false;
  if (seen.size >= 1000) seen.clear();
  seen.set(key, now);
  recent.push(now);
  return true;
}

async function save(env, time, head, body) {
  const plain = concat(new TextEncoder().encode(JSON.stringify(head) + '\n'), new Uint8Array(body ?? 0));
  const random = hex(crypto.getRandomValues(new Uint8Array(4)));
  const id = time.toISOString().slice(0, 19).replace(/[-:]/g, '').replace('T', '-') + '-' + random;
  await env.CAPTURES.put(id, await seal(env.PUBLIC_KEY, plain), { expirationTtl: env.KEEP_DAYS * 86400 });
}

// seal encrypts for the owner of publicKey: ECDH on P-256 with a new key each time,
// HKDF and AES-GCM. The AES key is used once, so its nonce can be zero.
async function seal(publicKey, plain) {
  const ecdh = { name: 'ECDH', namedCurve: 'P-256' };
  const theirs = Uint8Array.from(atob(publicKey), (c) => c.charCodeAt(0));
  const pair = await crypto.subtle.generateKey(ecdh, true, ['deriveBits']);
  const ours = new Uint8Array(await crypto.subtle.exportKey('raw', pair.publicKey));
  const shared = await crypto.subtle.deriveBits(
    { name: 'ECDH', public: await crypto.subtle.importKey('raw', theirs, ecdh, false, []) }, pair.privateKey, 256);
  const key = await crypto.subtle.deriveKey(
    { name: 'HKDF', hash: 'SHA-256', salt: concat(ours, theirs), info: new TextEncoder().encode('reqtape capture 1') },
    await crypto.subtle.importKey('raw', shared, 'HKDF', false, ['deriveKey']),
    { name: 'AES-GCM', length: 256 }, false, ['encrypt']);
  const sealed = await crypto.subtle.encrypt({ name: 'AES-GCM', iv: new Uint8Array(12) }, key, plain);
  return concat(new Uint8Array([1]), ours, new Uint8Array(sealed));
}

// Only a hash of the token is stored here. Others reach the site, as usual.
async function authorized(request, env) {
  const token = (request.headers.get('authorization') ?? '').replace(/^Bearer /, '');
  const hash = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(token));
  return hex(new Uint8Array(hash)) === env.TOKEN_SHA256;
}

async function download(url, env) {
  const headers = { 'cache-control': 'no-store' };
  const id = url.pathname.slice(prefix.length + 1);
  if (id) {
    const capture = await env.CAPTURES.get(id, 'stream');
    return new Response(capture ?? 'not found', { status: capture ? 200 : 404, headers });
  }
  const list = await env.CAPTURES.list({ cursor: url.searchParams.get('cursor') || undefined });
  return Response.json({ ids: list.keys.map((k) => k.name), cursor: list.list_complete ? '' : list.cursor }, { headers });
}

function concat(...parts) {
  const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let at = 0;
  for (const p of parts) {
    out.set(p, at);
    at += p.length;
  }
  return out;
}

const hex = (bytes) => [...bytes].map((b) => b.toString(16).padStart(2, '0')).join('');
