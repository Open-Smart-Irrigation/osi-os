'use strict';

const http = require('node:http');
const { request } = require('../lib/backend');
const SOURCE = 'loopback-http-forwarder';
const HEADERS = ['content-type', 'content-disposition', 'location', 'cache-control',
  'access-control-allow-origin', 'access-control-allow-methods', 'access-control-allow-headers',
  'access-control-allow-credentials'];

async function startIngress(upstream, emit) {
  const pending = new Map();
  const listener = http.createServer(async (req, res) => {
    const id = req.headers['x-osi-trace-stimulus'];
    const call = pending.get(id);
    if (!call) {
      res.writeHead(400).end();
      return;
    }
    const chunks = [];
    try {
      for await (const chunk of req) chunks.push(chunk);
      const raw = Buffer.concat(chunks);
      call.arrived = true;
      call.arrivedMs = performance.now();
      emit({ id, type: 'http-arrival', source: SOURCE, method: req.method, path: req.url,
        body: JSON.parse(raw.toString('utf8')) });
      const forwarded = request(upstream, req.method, req.url, raw, {
        authorization: req.headers.authorization, 'x-osi-trace-stimulus': id,
      });
      call.forwarded = true;
      const response = await forwarded;
      call.receivedMs = performance.now();
      call.responded = true;
      call.status = response.status;
      const headers = Object.fromEntries(HEADERS.filter(key => key in response.headers).map(key => [key, response.headers[key]]));
      const text = response.raw.toString('utf8');
      let body;
      try { body = { json: JSON.parse(text) }; } catch { body = { text }; }
      call.json = body.json;
      emit({ id, type: 'http-response', source: SOURCE, status: response.status, headers, ...body });
      res.writeHead(response.status, headers).end(response.raw);
    } catch (error) {
      call.error = error;
      res.writeHead(502).end();
    }
  });
  await new Promise((resolve, reject) => {
    listener.once('error', reject);
    listener.listen(0, '127.0.0.1', resolve);
  });
  return {
    send({ id, path, body, method = 'POST' }, authorization) {
      if (pending.has(id)) throw new Error('duplicate stimulus ' + id);
      const call = { arrived: false, forwarded: false, responded: false, sentMs: performance.now() };
      pending.set(id, call);
      call.done = request(listener.address().port, method, path, body, {
        authorization, 'x-osi-trace-stimulus': id,
      }).catch(error => { call.error ??= error; });
      return call;
    },
    stop: () => new Promise((resolve, reject) => listener.close(error => error ? reject(error) : resolve())),
  };
}

module.exports = { startIngress };
