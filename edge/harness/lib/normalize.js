'use strict';
// Volatile-value normalisation for T1. It keeps the *form* of each volatile
// value, so a different timestamp text form, a missing field, null versus
// absent, or a number versus a string still compares unequal.
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;
const ISO = /^(\d{4}-\d{2}-\d{2})T(\d{2}:\d{2}:\d{2})(\.\d+)?(Z|[+-]\d{2}:\d{2})$/;
const SQLTS = /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(\.\d+)?$/;
const HEX32 = /^[0-9a-f]{32}$/;
const BCRYPT = /^\$(2[abxy]?)\$(\d{2})\$[./A-Za-z0-9]{53}$/;
const TOKEN = /^[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{43}$/;
const EPOCH_MS = [1.5e12, 2.5e12];
const EPOCH_S = [1.5e9, 2.5e9];

function make() {
  const ids = new Map();
  const id = (kind, v) => { const k = kind + ':' + v; if (!ids.has(k)) ids.set(k, ids.size + 1); return `<${kind}#${ids.get(k)}>`; };
  function str(s, key) {
    if (UUID.test(s)) return id('uuid', s.toLowerCase()) + (s === s.toLowerCase() ? '' : ':upper');
    if (HEX32.test(s)) return id('hex32', s);
    let m = ISO.exec(s);
    if (m) return `<ts:iso${m[3] ? ':frac' + (m[3].length - 1) : ''}:${m[4] === 'Z' ? 'Z' : 'offset'}>`;
    if (SQLTS.test(s)) return `<ts:sql${s.includes('.') ? ':frac' : ''}>`;
    m = BCRYPT.exec(s);
    if (m) return `<bcrypt:${m[1]}:${m[2]}>`;
    if (TOKEN.test(s)) return '<token>';
    return s;
  }
  function num(n, key) {
    // Monotonic uptime (clock-derived, differs per boot and run); keeps the integer type.
    if (Number.isInteger(n) && /(^|_)uptime_ms$|uptimeMs$/.test(key || '')) return '<uptime-ms>';
    if (Number.isInteger(n) && n >= EPOCH_MS[0] && n <= EPOCH_MS[1]) return '<epoch-ms>';
    if (Number.isInteger(n) && n >= EPOCH_S[0] && n <= EPOCH_S[1] && /(_at|At|time|Time|ts|epoch|expires|iat|exp)$/.test(key || '')) return '<epoch-s>';
    return n;
  }
  function value(v, key) {
    if (v === null || v === undefined) return v;
    if (typeof v === 'string') {
      const s = str(v, key);
      if (s !== v) return s;
      // JSON text inside a string column or field: normalise inside, keep the marker.
      if ((v.startsWith('{') && v.endsWith('}')) || (v.startsWith('[') && v.endsWith(']'))) {
        try { return { '<json-text>': value(JSON.parse(v), key) }; } catch { /* plain text */ }
      }
      return v;
    }
    if (typeof v === 'number') return num(v, key);
    if (Array.isArray(v)) return v.map((x) => value(x, key));
    if (typeof v === 'object') {
      const out = {};
      for (const k of Object.keys(v)) out[k] = value(v[k], k);
      return out;
    }
    return v;
  }
  return { value };
}
module.exports = { make };
