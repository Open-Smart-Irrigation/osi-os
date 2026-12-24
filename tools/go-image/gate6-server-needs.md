# What gates 6 and 7 need from the test server

Gate 6 (interrupted command) and the "sync" point of gate 7 (power cut) talk to
`cloud_server.CloudServer`, the server of gate 3. `CutServer` in
`gate6_interrupted_command.py` extends it by overriding `answer()` and `link()`.
Gate 5 uses the same class to see the requests of the eight cloud timers, two of
them for the command poll.

## Interface used

| Name | Use |
|---|---|
| `CloudServer(folder)`, `with` | certificates in `folder`, server up while the block runs |
| `port`, `ADDRESS` | host port, and the address the guest forward uses |
| `username`, `password`, `token` | the account for the link and the token it hands out |
| `queue(kind, payload, **outer)` | leaves a command; its id |
| `answer(method, path, body, authorization)` | returns `(status, reply)`; runs in the thread of the request, so it may block |
| `link(body)` | returns `(status, reply)` for `/auth/local-sync` |
| `capturing(base)` in gate 3, `vm.reach(port)` | the guest's way to the server, set before the first boot |

## Requests

| Request | Answer |
|---|---|
| `POST /auth/local-sync` | the link reply of `CloudServer`, with `mqttBrokerUrl` set to `mqtt://127.0.0.1:1883`, so that heartbeats reach the guest's own broker and gate 5 can read them. `offlineVerifier` must fit the server's password: osi-edge checks every later login against it |
| `GET /api/v1/sync/gateways/<EUI>/pending-commands` | `{"commands": [...]}`: every queued command at every poll, also after its answer: `CutServer` answers `command-acks` itself, because `acknowledge()` takes the command away |
| `POST /api/v1/sync/gateways/<EUI>/command-acks` | `{"results": [{"commandId", "status": "ACKED"}]}`, or 503 while answers are refused |
| `POST /api/v1/sync/edge/events` | `{"results": [{"eventUuid", "status": "APPLIED"}]}`, or no reply while the path is held |
| `POST /api/v1/sync/edge/bootstrap` | `{"success": true}` |
| `POST /api/v1/sync/edge/history/batches`, `.../manifests`, `POST /auth/refresh-sync` | any status; 404 is enough, only the request is looked at |

The bodies of the sync requests are kept, because the gates compare answers and
event ids. The body of the link request and the `Authorization` header are not.

The guest reaches the server at `http://127.0.0.1:18080`. nginx in the guest
passes that on to `https://192.0.2.100`. osi-edge accepts plain HTTP on loopback
only, and trusts no certificate beyond the ones compiled into it; this way the
binary of the image runs unchanged.

## Command

An open is `commandType` `OPEN_FOR_DURATION` with `commandId`, `eventUuid`,
`leasedToGateway`, `actorUserUuid`, `effectKey`
`irrigation:manual:<valve EUI>:cloud:<eventUuid>` and a payload with `device_eui`,
`duration_minutes`, `effect_key` and `actor_user_uuid`. Each case uses another
number of minutes, which tells its frame (`41` and the minutes, port 2) from the
others on the air.

## How each cut moment is chosen

- Gate 6, expiry (no cut): an open with `expires_at` 120 s ahead waits in
  ChirpStack while the valve is silent. The valve reports only after the guest's
  clock has passed the expiry, and must get nothing. An open that expires in an
  hour goes the same way and must arrive once. Without a queue row before the
  expiry the case is not judged. Both answers must say that ChirpStack took the
  open (`APPLIED`, `transport_pending`, phase `ACCEPTED`) and name no valve state.
  The gate has no cloud broker, so it does not see the status message on MQTT.
  The server offers both commands to the end of the run: osi-edge must answer
  them again after the expiry, and a frame of theirs that comes after the check
  is red as well. When the valve gets nothing although
  ChirpStack gave the radio a frame, the case is not judged: a slow emulator
  loses a frame without a word, and an expired open lost that way would look
  like the right silence. Gates 6 and 7 compare both numbers.
- Gate 6, answer pending: the server refuses answers with 503. When the first
  answer arrives, osi-edge is killed. Proof: the ledger row holds a final result
  and the answer still waits in `command_ack_outbox`.
- Gate 6, transport open: ChirpStack is stopped with SIGSTOP, so the enqueue gets
  no reply and stays open for 20 s. A loop in the guest kills osi-edge once the
  open's record says `ATTEMPTED`, then lets ChirpStack go on. Proof: the
  record still says `ATTEMPTED`, the ledger `IN_PROGRESS`, and no answer waits.
- Gate 7, sync: the server holds `/edge/events` while events at least 75 s old
  wait. The power goes while such a request is less than 10 s old and has no
  reply; osi-edge gives up after 30 s. Proof: the request has events that waited
  and was still held when the emulator had ended.

- Gate 7, openings: the power goes within about a second after the simulated valve
  accepted the open. Proof: the frame itself, before the emulator is ended. This
  is done for seven openings: by hand, by the timed action, from a one-time
  schedule, from the daily check at 06:00, and an open, a partial opening and a
  flushing from the cloud. The README has the list, also of those without a cut.
- Gate 7, end of the run: 150 s of listening and an empty queue in ChirpStack, then
  all command frames of the run are judged together.

A cut without its proof is not judged (exit 2).

## The rule for openings

Gates 6 and 7 take `--open-rule`. The value is set by whoever chooses the image,
together with the commit of the Go change that stores an opening safely on the
card before it is sent.

| Value | Interrupted open without an acting user, no answer | Record of a sent open is gone |
|---|---|---|
| not set | not judged, and the run ends with exit 2 | not judged |
| `before` | finding | finding |
| full commit of the change | red | red |

After the change, "applied" is red as well for an open without an acting user. A
second open frame is red under every value, and so is an answer that does not
agree with the radio: "applied" needs one frame and "rejected" needs none. With
`before`, gate 7 adds to a second opening why it is expected on that image.
