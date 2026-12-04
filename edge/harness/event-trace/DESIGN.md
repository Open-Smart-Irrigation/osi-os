# Paired valve event-trace design

The driver runs the same scenario twice against the pinned Node-RED oracle and twice against Go. Each run owns a synthetic SQLite database and loopback MQTT and ChirpStack peers. The database and radio queue survive a process restart within a run. Product code runs the HTTP routes, MQTT subscribers, timer callbacks and recovery logic. The stand-in can delay an RPC reply after applying its queue effect.

## Schedule and clocks

Each scenario releases work at named checkpoints and records elapsed monotonic time from the start of its run. A checkpoint names the evidence that releases the next stimulus. The driver bounds every wait and treats a missing checkpoint as incomplete evidence. A timer named in the trace is either a production wake or an explicit test control call, with the origin recorded separately.

Both processes use UTC and their native wall clocks. The driver selects one shared UTC anchor for the history payloads and supplies identical input bytes. The ONCE seed is made due relative to that anchor. The native boot delay stays at 20 seconds. A cut of an outstanding RPC waits for process death and peer disconnect before abandoning the reply and starting the next process. The logical timer control can drive post-restart recovery before another automatic wake. Elapsed times and process-local callback clocks are retained for diagnosis.

| Scenario | Required observations |
| --- | --- |
| `timer-cancel` | The live ONCE wake commits an attempted open and reaches the fake enqueue. The product admits the manual cancel request while that reply is held. The fake acknowledges the enqueue, and the trace records any flush, write and cancel response. |
| `ack-history` | The timed open reaches the fake enqueue. The driver holds the SQLite writer and sends the first burst segment. After the product receives eight MQTT packets, the fake acknowledges the enqueue. The product's gRPC continuation runs during the writer hold. The driver then sends the other eight packets, waits for product receipt and releases the writer. Both sides must commit all 16 uplinks. |
| `restart-open` | The process dies after ChirpStack queues the timed open and before it receives the enqueue acknowledgement. The next process opens the same database, drives the recovery tick and reads the same fake radio queue. The scenario checks SQLite integrity, the original receipt and one enqueue across both generations. |

The existing H2 history with a failed acceptance write and failed cancel flush remains independently runnable.

## Trace and comparison

Each trace has ordered effect events, an identity map, timed stimulus and runtime observations, and the scenario assertions. SQLite triggers record selected writes in the same transaction as the product changes. The driver drains committed entries at observable boundaries and retains SQL sequence order. The observer can bound the visibility of a commit between two reads. It has no measurement of the commit's exact timestamp.

Record radio arrivals and queue effects where the fake receives them, replies where it returns them, MQTT packets at broker admission before fan-out, and HTTP status, selected headers and body where the forwarder receives them. Node-RED hooks record product HTTP entry, inject sends, deliveries and completions. A Go binary built with the `eventtrace` tag records corresponding entry, timer, valve writer and enqueue continuation diagnostics. These internal diagnostics prove scenario admission and help explain a difference. Their implementation-specific sequences are outside cross-backend equality.

The comparator requires equal ordered effects and retains array order, frame bytes, status, identifiers without a declared role and changes in effect multiplicity. Object key order and generated wall-clock values use the existing cassette normalization. Anchor generated identifiers to a captured durable row or radio receipt before comparing. In the unlinked history fixture, the synthetic KIWI inserts may interleave with the open's valve writes and HTTP reply after writer release. These inserts and valve operations use disjoint rows and the route performs no sensor read. Preserve each stream's order and treat every other effect as a fence, including the acknowledgement and the writer release marker. A changed valve decision, acknowledgement order, duplicate enqueue or extra committed write is a difference. Keep the existing H2 discrepancy visible under these rules.

## Repeatability and controls

Drive overlap with observable barriers. Use monotonic deadlines for waits and record their errors. Finish with scenario-specific effects and terminal state, followed by a bounded drain. Compare each backend's self-repeat before interpreting a cross-backend difference. Retain all traces even on a red comparison. A negative control swaps the Go trace's enqueue effect and enqueue acknowledgement and must diverge from the original Go trace at that swap. This isolates the control from any pre-existing Node-RED/Go discrepancy.

Use the release-smoke oracle pin and record the Node, Node-RED and SQLite versions, input and binary hashes and the source revision. The command exits 0 for a passing pair and control, 1 for a measured difference and 2 for incomplete evidence. The host slice supplies evidence for these fixture histories. The candidate's full G2 evidence also needs the frozen oracle, timer tie histories, linked history selection and the other valve-reaching workers.
