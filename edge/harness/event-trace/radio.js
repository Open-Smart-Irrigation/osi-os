'use strict';

const path = require('node:path');
const { createRequire } = require('node:module');
const standin = require('../chirpstack-standin');
const load = createRequire(path.resolve(__dirname, '../../../scripts/fixtures/release-smoke/package.json'));
const SOURCE = 'chirpstack-standin';

async function startRadio(run, emit, { recordReplies = false, recordFrames = false } = {}) {
  const grpc = load('@grpc/grpc-js');
  const { DeviceServiceService } = load('@chirpstack/chirpstack-api/api/device_grpc_pb');
  const state = { cs: { queue: {}, calls: [] } };
  const flushByRequest = new WeakMap();
  let seen = 0, primary;
  const barriers = new Map();

  class ObservedServer extends grpc.Server {
    addService(service, handlers) {
      if (service !== DeviceServiceService) return super.addService(service, handlers);
      const wrapped = { ...handlers };
      for (const rpc of ['enqueue', 'getQueue', 'flushQueue']) {
        wrapped[rpc] = (call, callback) => {
          const target = call.request.getQueueItem?.() ?? call.request;
          const eui = target.getDevEui().toUpperCase();
          const frame = recordFrames && rpc === 'enqueue' ? {
            port: target.getFPort(), hex: Buffer.from(target.getData_asU8()).toString('hex'),
            confirmed: target.getConfirmed(), encrypted: target.getIsEncrypted(), pending: target.getIsPending(),
            flush: flushByRequest.get(call.request),
          } : undefined;
          emit({ type: 'radio-arrival', source: SOURCE, rpc, eui, ...(frame ? { frame } : {}) });
          const gate = [...barriers.values()].find(barrier => barrier.rpc === rpc && barrier.eui === eui && !barrier.seen);
          if (gate) gate.seen = true;
          handlers[rpc](call, (error, reply) => {
            for (const effect of state.cs.calls.slice(seen)) {
              emit({ type: 'radio-effect', source: SOURCE, effect });
            }
            seen = state.cs.calls.length;
            const respond = () => {
              if (recordReplies) {
                emit({ type: 'radio-reply', source: SOURCE, rpc, eui,
                  code: error?.code ?? 0, receipt: reply?.getId?.() ?? null });
              }
              callback(error, reply);
            };
            if (!gate) return respond();
            gate.call = call;
            gate.release = () => {
              if (call.cancelled) throw new Error('held radio RPC expired before release');
              gate.releaseMs = performance.now();
              emit({ type: 'barrier-release', source: SOURCE, id: gate.id, rpc });
              gate.release = null;
              respond();
            };
            gate.heldMs = performance.now();
            emit({ type: 'barrier-held', source: SOURCE, id: gate.id, rpc });
          });
        };
      }
      if (!recordFrames) return super.addService(service, wrapped);
      const original = service.enqueue.requestDeserialize;
      const { BinaryReader } = load('google-protobuf');
      return super.addService({ ...service, enqueue: { ...service.enqueue, requestDeserialize(bytes) {
        const request = original(bytes);
        // The pinned JS API predates EnqueueDeviceQueueItemRequest field 2.
        // Read the flush flag from the incoming protobuf before it is lost.
        const reader = new BinaryReader(bytes);
        let flush = false;
        while (reader.nextField()) {
          if (reader.getFieldNumber() === 2) flush = reader.readBool();
          else reader.skipField();
        }
        flushByRequest.set(request, flush);
        return request;
      } } }, wrapped);
    }
  }

  // start() reads TMPDIR while registering its existing radio-fault handler.
  const tmp = process.env.TMPDIR;
  process.env.TMPDIR = run;
  let fake;
  try {
    fake = await standin.start(state, name => name === '@grpc/grpc-js' ? { ...grpc, Server: ObservedServer } : load(name));
  } finally {
    if (tmp === undefined) delete process.env.TMPDIR;
    else process.env.TMPDIR = tmp;
  }
  return {
    url: fake.url,
    arm(id, rpc, eui, secondary = false) {
      if (barriers.has(id) || (!secondary && barriers.get(primary)?.release)) throw new Error('radio reply already held');
      barriers.set(id, { id, rpc, eui });
      if (!secondary) primary = id;
    },
    held: (id = primary) => typeof barriers.get(id)?.release === 'function',
    timing: (id = primary) => ({ heldMs: barriers.get(id)?.heldMs, releaseMs: barriers.get(id)?.releaseMs }),
    release: (id = primary) => {
      const barrier = barriers.get(id);
      if (!barrier?.release) throw new Error('no radio reply held');
      barrier.release();
    },
    cancelled: (id = primary) => barriers.get(id)?.call?.cancelled === true,
    abandon() {
      const barrier = barriers.get(primary);
      if (!barrier?.release || !barrier.call.cancelled) throw new Error('RPC must be cancelled before abandonment');
      emit({ type: 'barrier-abandoned', source: SOURCE, id: barrier.id, rpc: barrier.rpc });
      barriers.delete(primary);
    },
    queue: eui => (state.cs.queue[eui] || []).map(item => item.getId()),
    stop: fake.stop,
  };
}

module.exports = { startRadio };
