# Edge rewrite release deltas

The G1 measurements use Node-RED at `7f6fd15b9`. This ledger tracks changes after that pin that the candidate must replay or explicitly disposition. The current comparison is with main at `dfbed1c59`. The 0.9 release candidate will supply the final oracle.

| Node-RED source | Change to account for | Candidate proof | Port status |
|---|---|---|---|
| `5ae97de52` (#768, from #766) | Unlink leaves startup with an empty `DEVICE_MQTT_PASSWORD`. The shipped settings loader protects that key from the legacy fallback, and the pinned Go loader leaves it eligible. | Compare the actual Node-RED settings loader with Go on identical synthetic startup state. For an unlinked start, the empty value must survive a retained fallback value. A linked init value and a separate profile fallback are controls. Verify the rest of the unlink change through the paired sync traces. | Candidate check and separate guard and runtime patches proven on a local worktree. Open until port review, integration and candidate re-run. |
| `83b481df3` (#773, from #770) | Fresh first-account registration stores the admin role with scoped access disabled. | First-registration and auth cassettes in both scope modes. Compare persisted role and route responses. | Open |
| `84d9a60c8` (#763) | The gateway reports its zone apply capability. | Compare advertised capabilities, zone command application and acceptance in the paired sync suite. | Open |
| `86bf19b7f` (#774), `0f9106ce5` (#775), `0477dc6cd` (#777) | Broker certificate verification, TLS endpoint checks and broker fallback changed. | Re-run switch and cloud connection vectors, then compare candidate link and reconnect traces with the local cloud stand-in. | Open |
| `1c81683c1` (#778) | The service ordering and cleanup deadline changed on boot. | Check candidate cold boot and recovery during the T2–T4 runs on the target boards. | Open |

## Unlink startup evidence

The original Go guard parsed the JavaScript set by splitting the text at commas. The inline comment before the new key became part of the reported key. That error exposed source text and gave a misleading key name. A comment-aware extraction passed its regression test and identified `DEVICE_MQTT_PASSWORD` by name. The comparison was still red.

The paired behavior check executes the shipped settings loader against an in-memory filesystem fixture and the real Go loader against the same synthetic bytes. Node-RED preserves the empty init value on an unlinked start. The pinned Go loader fills it from the fixture. Both loaders preserve the linked init value and load the unrelated profile fallback. Adding the key to Go's protected set makes the guard and both paired scenarios pass on the current-main proof checkout.

The proof covers startup environment resolution. Candidate qualification still requires independently reviewed changes, the complete unlink flow, and the freeze oracle re-run. The public draft #784 stays on the G1 pin.
