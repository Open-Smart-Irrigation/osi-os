'use strict';
// Comparison adapter: projector result -> K3 fixture spelling. It renames fields and
// translates the two closure spellings only. It has no access to a fixture ID, an
// expected record or a fixture object, and derives no verdict of its own: every value
// it emits is a value the projector put on its result. `sources` records where each
// emitted field came from, for the evidence report.
function adaptOutcome(result) {
  const fields = {};
  const sources = {};
  const put = (key, value, source) => { fields[key] = value; sources[key] = source; };
  const { admission, transport, observation, verdicts, closure } = result || {};
  if (admission && admission.state) {
    put('admission', admission.state, 'projector');
    put('layer', admission.layer, 'projector');
    if (admission.reason != null) put('reason', admission.reason, 'projector (raw producer reason carried)');
  }
  if (transport && transport.state) put('transport', transport.state, 'projector');
  if (observation && observation.state) {
    put('observation', observation.state, 'projector');
    put('reconciliation_state', observation.raw_reconciliation_state, 'projector (raw durable row carried)');
    put('observed_open_at', observation.observed_open_at, 'projector (raw durable row carried)');
    put('observed_close_at', observation.observed_close_at, 'projector (raw durable row carried)');
    put('measured_flow_liters', observation.measured_flow_liters, 'projector');
  }
  if (verdicts) for (const [key, value] of Object.entries(verdicts)) put(key, value, 'projector');
  if (result && result.cancellation && Object.hasOwn(result.cancellation, 'proof')) put('cancellation_proof', result.cancellation.proof, 'projector');
  if (closure && Object.hasOwn(closure, 'physically_closed')) {
    put('physical_closed', closure.physically_closed, 'projector');
    put('physically_closed', closure.physically_closed, 'projector');
  }
  return { fields, sources };
}
module.exports = { adaptOutcome };
