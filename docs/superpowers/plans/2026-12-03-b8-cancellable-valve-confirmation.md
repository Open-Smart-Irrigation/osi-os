# B8: cancellable valve confirmation

Opening a valve from the STREGA device card can move water after a double tap, two
key presses or one held key, and there is no way to cancel once the card is armed.
This plan replaces the armed button with the existing `ValveOpenDialog` and closes
the same class of gap in the three valve dialogs. It is a risk-class change because
it alters an actuator interaction. Production code waits for plan review.

Base: `a3e44b7a6e3c0b72fdc7fedeb37a6b61c955ccb5` (live `main` on 2026-12-03). Batch B8 of
the UI FIX-LIST, issue 72.

Accepted with four addenda on 5 December; see "Accepted addenda" below.

## Reproduced on the base

All commands were intercepted mocks. No gateway was contacted.

| Action on the base | Commands sent |
|---|---|
| Card: double click, Enter twice, or Space twice on Open | 1 |
| Card: Enter held for six repeats on Open | 3 |
| Card: any way to cancel after arming | none exists |
| Open dialog: Confirm, Escape while in flight, reopen, Confirm | 2 |
| Open, settings and service dialogs: Confirm activated twice in one batch | 2 |
| Settings: pointer click on "Yes, close it", which takes the place of the pressed button | 1 |
| Service dialog: edit a value after arming | 0, but the confirmation stays up; its send function reads the edited value (from the code) |

Escape and the backdrop also close the dialogs during a request, although Cancel and the
header button are disabled then. An operator reads that as a cancel; the command is already
on its way.

## Scope

| Slice | Content | State |
|---|---|---|
| 1 | Issue 72: card confirmation, `ValveOpenDialog` dismissal and double activation | code below, for review |
| 2 | Confirmation handling in `ValveSettingsDialog` and `ValveServiceDialog` | code below, for review |
| Finding F1 | `StregaValveCard` settings panel sends timed action, partial opening and flush on one activation | red test only; needs a CTO disposition |
| Later addendum | Presentation in 14, 58, 61 and 71 | no command path; not in this plan |
| Integrator | 61 preset unit, 68 labels | proposed keys attached to the batch evidence |

Not changed: backend files, `services/api.ts`, `valveCommandHold.ts`, request payloads,
`useModalFocus`, shared headers, routes, locale files and shared tests. Moving "Close valve
now" out of settings (issue 61) is held: `scripts/verify-command-safety.js` confines bare
`CLOSE` to `ValveSettingsDialog`. The delivery plan of 2026-12-03 orders B8 after the EB7a
contract, so this branch must be reconciled with that contract before it merges.

## Decisions for review

1. **The card keeps its duration field and the "Open N min" label.** The dialog starts from
   the card's minutes, never from `defaultOpenMinutes`, so the untouched path still sends
   `duration_seconds: 300`. Demo specs look for an exact, unscoped `Open` button, and a
   second one would break them. Merging the two duration fields (issue 58) is left out.
2. **The card does not save the default duration.** The panel follows an open with
   `valvesAPI.updateSettings`; the card has never done that and the tests refuse it.
3. **`ValveOpenDialog` takes a narrower `ValveOpenTarget`.** The card may have no valve-list
   row yet. Without a zone time zone the closing time uses the browser's zone, as the card's
   other times do.
4. **Failures stay on the card.** `handleOpen` still catches everything, so a gateway refusal
   shows its own message on the card and the dialog closes. After no answer the opener is
   disabled by the open hold, so focus moves to the message.
5. **Nothing can be left while a request is in flight.** Escape and the backdrop match the
   already disabled Cancel and header button. From the panel that lasts through the command,
   its default-duration write and its list refresh, as `busy` already does today.
6. **A pointer activation within 400 ms of a confirmation appearing is ignored.** A dialog can
   appear under a finger that is still double tapping. `pointer-events: none` makes a real tap
   miss and lets Playwright wait; the handler check covers the rest. Keyboard and assistive
   activation has click detail 0 and is not delayed. jsdom has no layout, so the tests prove
   the handler, not the geometry; that remains a browser check.
7. **Service dialog: editing a value withdraws its confirmation**, and arming moves focus to
   Cancel instead of losing it.

`ValveOpenDialog`'s Confirm stays the last button, which the public keyboard spec depends on.
`verify-command-safety.js` literals stay in the card through `isInvalidOpenDuration`.

## Tests, written first

| File | Base result |
|---|---|
| `src/components/farming/__tests__/B8StregaConfirmCancel.test.tsx` | 18 of 18 fail |
| `src/components/farming/valves/__tests__/B8ValveDialogConfirmation.test.tsx` | 31 of 51 fail; the 20 passing cases pin leaving before submission |
| `src/components/farming/__tests__/B8StregaSettingsOneTap.test.tsx` (F1) | 3 of 3 fail |

"Sends nothing" asserts zero calls on every mocked write client. The card's cancel and double
activation cases then confirm once and expect exactly one `OPEN_FOR_DURATION` payload, which
shows the mock was live. Keyboard cases use `user-event`, because a fired `keydown` does not
activate a button in jsdom. `StregaValveCard.noAnswer.test.tsx` changes one mocked label in
slice 1, since the confirmation label now comes from `openDialog.confirm`.

## Execution

Each slice is one commit. Extract its block below to a file outside the checkout, run
`git apply --check`, then `git apply`. Stop on any difference from the expected result.

```bash
cd web/react-gui
# LOCK: the workstation's local-test lock file, named in the dispatch
flock "$LOCK" npx vitest run src/components/farming/__tests__/B8StregaConfirmCancel.test.tsx
flock "$LOCK" npx vitest run src/components/farming/valves/__tests__/B8ValveDialogConfirmation.test.tsx
flock "$LOCK" npx vitest run src/components/farming/__tests__/ValveCard.test.tsx
flock "$LOCK" npx vitest run src/components/farming/__tests__/StregaValveCard.noAnswer.test.tsx
flock "$LOCK" npx vitest run src/components/farming/__tests__/DeviceCardFooterAllCards.test.tsx
flock "$LOCK" npx vitest run src/components/farming/valves/__tests__
flock "$LOCK" node scripts/run-tsx-tests.mjs 'tests/stregaValveCard.test.ts'
cd ../..
node scripts/verify-command-safety.js
node scripts/verify-doc-hygiene.js
git diff --check
```

Expected after slice 1: 18 of 18 card cases and all nine `ValveOpenDialog` cases pass. The 26
failing settings and service cases still fail. After slice 2: 51 of 51. The existing suites
pass unedited except for the one label named above. F1's three cases stay red until its
disposition; if F1 is refused or moved, delete its test file in the same commit that records
the decision. No commit with a red test leaves this private branch.

The dispatcher runs full `test:unit`, `typecheck`, `build` and the browser checks at 390, 768
and 1440 px in both themes. Those include a physical double tap on a touch profile and the
longest German and French labels. Sol reviews the diff separately and the CTO signs the exact
head; a new commit voids both.

## Finding F1

`ConfigPanel` in `StregaValveCard.tsx` calls `setTimedAction`, `setPartialOpening` and
`setFlushing` directly from `onClick`. `ValveServiceDialog` asks for confirmation before the
same three commands, because one tap must not move water. The proposed fix mirrors that
confirmation with the existing `valves.serviceDialog.*` strings and no new keys. It is outside
the FIX-LIST text of B8, so it needs a decision on whether to land here or in its own change.

## Accepted addenda (5 December 2026)

Four reviewed addenda amend this plan. The edge lead accepted the plan with them on 5 December,
at main `ac40c18a170549497e394e2fbb7fd03bbd3f0c73`. Their full texts and patch files stay with
the sealed review packets; the decisions are recorded here. The diffs below are the original
review copy, and the commits carry the amended code.

| Addendum (manifest sha256) | Decision |
|---|---|
| 1 (`91952885…`) | F1 is in scope, as its own commit after slice 2, by CTO ruling. The settle window is 500 ms. The farm simulator phone fixture presses the dialog's confirmation; the CTO approved that hunk. P1: the card's settings panel ignores an outside press and the gear until its own request settles. P2: a no-answer message stays until the panel is dismissed, and the hold persists. |
| 2 (`e743b164…`) | The panel's open dialog is locked for the command request only. The default-duration save and the list refresh run after it closes, one valve at a time, and cannot close, lock or refill a newer dialog. A second open of a valve is refused while one is in flight. A failed reload is logged, never reported as "could not send". |
| 3 (`f25c0df3…`) | The F1 in-flight case asserts the panel stays open right after the outside press. |
| 4 (`15bc55c3…`) | Opening what is already open keeps its dialog object, so its own completion still closes it; a later opening gets a new object. |

Named limit N8, accepted by the CTO: while an open is pending, assistive or scripted activation
behind the modal can select another action for the same valve and return to Open; the dialog can
then stay open with Confirm enabled after the first command succeeds. A second command needs a new
confirmation.

Luganda: locale custody owns the later reuse of the card's human text for
`valves:openDialog.confirm`. No locale file is part of this change.

Expected results, recorded in the fail-first run on the tests commit (5 December): card 18 of 18
red, dialogs 35 of 55, F1 34 of 37, open dialog follow-up 18 of 23, and the two new panel cases.
After slice 1 the dialogs keep 30 red; slice 2 clears them; F1 gives 37 of 37.

## Slice 1 code

```diff
--- a/web/react-gui/src/components/farming/StregaValveCard.tsx
+++ b/web/react-gui/src/components/farming/StregaValveCard.tsx
@@ -4,6 +4,7 @@
 import { devicesAPI, stregaAPI, valveAPI, type IrrigationActuation } from '../../services/api';
 import { holdValveOpen, isNoAnswerTimeout, isUnknownValveOutcome, isValveOpenHeld, useValveOpenHeld } from '../../services/valveCommandHold';
 import { useDismissOnPointerDown } from '../../hooks/useDismissOnPointerDown';
+import { ValveOpenDialog, type ValveOpenTarget } from './valves/ValveOpenDialog';
 import { useTranslation } from 'react-i18next';
 import { DeviceCardFooter } from './shared/DeviceCardFooter';
 import { EditableName } from './shared/EditableName';
@@ -42,6 +43,10 @@
 const MAX_STREGA_INTERVAL_MINUTES = 255;
 const MAX_STREGA_TIMED_ACTION_AMOUNT = 255;

+function isInvalidOpenDuration(durationMinutes: number): boolean {
+  return !Number.isInteger(durationMinutes) || durationMinutes < 1 || durationMinutes > 255;
+}
+
 type RecognizedStregaModel = StregaModel | 'UNKNOWN';
 type TimedActionUnit = 'seconds' | 'minutes' | 'hours';

@@ -768,10 +773,12 @@
     onUpdate();
   };
   const [loading, setLoading] = useState<'OPEN' | null>(null);
-  // One tap must not move water. The Valve control panel already requires an explicit
-  // confirm (ValveOpenDialog); this card went straight to controlValve, so the same valve
-  // was laxer here than there. osi-os#171.
-  const [confirmOpen, setConfirmOpen] = useState(false);
+  // One tap must not move water (osi-os#171), and neither must two: the minutes to confirm in
+  // ValveOpenDialog, the panel's own confirmation, or null while nothing is being confirmed.
+  const [confirmMinutes, setConfirmMinutes] = useState<number | null>(null);
+  const openerRef = useRef<HTMLButtonElement>(null);
+  const errorRef = useRef<HTMLDivElement>(null);
+  const wasConfirming = useRef(false);
   // An open that got no answer may have reached the valve (services/valveCommandHold.ts).
   const openHeld = useValveOpenHeld(device.deveui);
   const [error, setError] = useState<string | null>(null);
@@ -834,9 +841,40 @@
     setEnclosureHistory({ ...first, initialField: first.field, seriesOptions });
   };

-  const handleOpen = async () => {
+  useEffect(() => {
+    setConfirmMinutes(null);
+  }, [readOnly, device.deveui]);
+
+  // ValveOpenDialog returns focus to the opener, which cannot take it while opening is held.
+  useEffect(() => {
+    const closed = wasConfirming.current && confirmMinutes === null;
+    wasConfirming.current = confirmMinutes !== null;
+    if (closed && openerRef.current?.disabled) errorRef.current?.focus();
+  }, [confirmMinutes]);
+
+  const openTarget: ValveOpenTarget = {
+    deviceEui: device.deveui,
+    name: device.name,
+    timezone: timeZone ?? valve?.timezone ?? null,
+    flowRateLpm: valve?.flowRateLpm ?? null,
+    // The card's own minutes, not the valve's saved default.
+    defaultOpenMinutes: confirmMinutes,
+  };
+
+  const requestOpen = () => {
     const durationMinutes = Number(openDurationMin);
-    if (!Number.isInteger(durationMinutes) || durationMinutes < 1 || durationMinutes > 255) {
+    if (isInvalidOpenDuration(durationMinutes)) {
+      setError(t('stregaValve.invalidOpenDuration'));
+      return;
+    }
+    setError(null);
+    // Not every browser focuses a clicked button; the dialog returns focus to what had it.
+    openerRef.current?.focus();
+    setConfirmMinutes(durationMinutes);
+  };
+
+  const handleOpen = async (durationMinutes: number) => {
+    if (isInvalidOpenDuration(durationMinutes)) {
       setError(t('stregaValve.invalidOpenDuration'));
       return;
     }
@@ -939,7 +977,7 @@
       <p className="text-xs text-[var(--text-tertiary)] font-mono mb-3 truncate">{device.deveui}</p>

       {error && (
-        <div className="bg-[var(--error-bg)] border border-[var(--error-bg)] text-[var(--error-text)] px-3 py-2 rounded-lg mb-4 text-sm">
+        <div ref={errorRef} role="alert" tabIndex={-1} className="bg-[var(--error-bg)] border border-[var(--error-bg)] text-[var(--error-text)] px-3 py-2 rounded-lg mb-4 text-sm">
           {error}
         </div>
       )}
@@ -1075,9 +1113,12 @@
             className="w-full rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-sm text-[var(--text)]"
           />
           <button
-            onClick={() => { if (!confirmOpen) { setConfirmOpen(true); return; } setConfirmOpen(false); void handleOpen(); }}
+            ref={openerRef}
+            type="button"
+            aria-haspopup="dialog"
+            onClick={requestOpen}
             disabled={loading !== null || openHeld}
-            className={`mt-1 w-full ${confirmOpen ? 'bg-[var(--warn-border)] text-[var(--on-warn)]' : 'bg-[var(--primary)] hover:bg-[var(--primary-hover)] text-[var(--on-primary)]'} disabled:bg-[var(--border)] font-bold text-base py-3 touch-target rounded-lg transition-colors disabled:cursor-not-allowed disabled:text-[var(--text-disabled)] flex items-center justify-center gap-2`}
+            className={`mt-1 w-full bg-[var(--primary)] hover:bg-[var(--primary-hover)] text-[var(--on-primary)] disabled:bg-[var(--border)] font-bold text-base py-3 touch-target rounded-lg transition-colors disabled:cursor-not-allowed disabled:text-[var(--text-disabled)] flex items-center justify-center gap-2`}
           >
             {loading === 'OPEN' ? (
               <>
@@ -1085,12 +1126,10 @@
                 {t('stregaValve.opening')}
               </>
             ) : (
-              confirmOpen
-                ? t('stregaValve.confirmOpen', { minutes: openDurationMin, defaultValue: 'Confirm — open for {{minutes}} min' })
-                // Copy repair (fresh review C2): a verb form, not the OPEN/OUVERTE status
-                // word -- fr previously rendered "OUVERTE 5 min" (an adjective, not an
-                // instruction to act).
-                : t('stregaValve.openFor', { minutes: openDurationMin, defaultValue: 'Open {{minutes}} min' })
+              // Copy repair (fresh review C2): a verb form, not the OPEN/OUVERTE status
+              // word -- fr previously rendered "OUVERTE 5 min" (an adjective, not an
+              // instruction to act).
+              t('stregaValve.openFor', { minutes: openDurationMin, defaultValue: 'Open {{minutes}} min' })
             )}
           </button>
         </div>
@@ -1108,6 +1147,16 @@
       {/* Gen1 reports a percentage; Gen2 stores bat_pct null and its voltage, shown raw. */}
       <DeviceCardFooter lastSeen={device.last_seen} batteryPercent={device.latest_data?.bat_pct} rawBatteryVoltage={device.latest_data?.bat_v} />

+      {!readOnly && confirmMinutes !== null && (
+        <ValveOpenDialog
+          key={device.deveui}
+          valve={openTarget}
+          open
+          onClose={() => setConfirmMinutes(null)}
+          onSubmit={handleOpen}
+        />
+      )}
+
       {enclosureHistory && (
         <SensorMonitor
           deveui={device.deveui}
--- a/web/react-gui/src/components/farming/__tests__/StregaValveCard.noAnswer.test.tsx
+++ b/web/react-gui/src/components/farming/__tests__/StregaValveCard.noAnswer.test.tsx
@@ -18,7 +18,7 @@
       'commandNoAnswer.open': NO_ANSWER_OPEN,
       'stregaValve.failedToOpen': 'Failed to open valve',
       'stregaValve.openFor': 'Open for 5 min',
-      'stregaValve.confirmOpen': 'Confirm open',
+      'openDialog.confirm': 'Confirm open',
     } as Record<string, string>)[key] ?? options?.defaultValue ?? key,
     i18n: { language: 'en' },
   }),
--- /dev/null
+++ b/web/react-gui/src/components/farming/valves/useConfirmSettle.ts
@@ -0,0 +1,27 @@
+import { useEffect, useState, type CSSProperties, type MouseEvent } from 'react';
+
+export const CONFIRM_SETTLE_MS = 400;
+const UNSETTLED: CSSProperties = { pointerEvents: 'none' };
+
+/**
+ * The second half of a double tap can land on a confirmation that appeared under the finger.
+ * For the first 400 ms after `shown` names a confirmation, pointer activations of it are
+ * ignored. Keyboard and assistive activation (click detail 0) is never delayed: initial focus
+ * is not on the sending control, so a held key cannot reach it.
+ */
+export function useConfirmSettle(shown: string | null): {
+  style: CSSProperties | undefined;
+  ignores: (event: MouseEvent) => boolean;
+} {
+  const [settled, setSettled] = useState<string | null>(null);
+  useEffect(() => {
+    if (shown === null) return;
+    const timer = setTimeout(() => setSettled(shown), CONFIRM_SETTLE_MS);
+    return () => {
+      clearTimeout(timer);
+      setSettled(null);
+    };
+  }, [shown]);
+  const ready = shown !== null && settled === shown;
+  return { style: ready ? undefined : UNSETTLED, ignores: event => !ready && event.detail > 0 };
+}
--- a/web/react-gui/src/components/farming/valves/ValveOpenDialog.tsx
+++ b/web/react-gui/src/components/farming/valves/ValveOpenDialog.tsx
@@ -5,9 +5,14 @@
 import { estimateLiters } from './valveState';
 import { formatTime } from '../../../utils/datetime';
 import { isValveOpenHeld, useValveOpenHeld } from '../../../services/valveCommandHold';
+import { useConfirmSettle } from './useConfirmSettle';
+
+/** What the dialog shows and bounds. A device without a valve-list row has no known time zone. */
+export type ValveOpenTarget =
+  Pick<ValveSummary, 'deviceEui' | 'name' | 'defaultOpenMinutes' | 'flowRateLpm'> & { timezone: string | null };

 export interface ValveOpenDialogProps {
-  valve: ValveSummary;
+  valve: ValveOpenTarget;
   open: boolean;
   onClose: () => void;
   onSubmit: (minutes: number) => Promise<void>;
@@ -22,9 +27,9 @@
  * pass `undefined` to `Intl`, which is the operating system's locale, not the
  * app language.
  */
-function formatClosesAt(minutes: number, timeZone: string, language: string | undefined): string {
+function formatClosesAt(minutes: number, timeZone: string | null, language: string | undefined): string {
   const at = new Date(Date.now() + minutes * 60_000);
-  return formatTime(at, language, { timeZone }) ?? '—';
+  return formatTime(at, language, timeZone ? { timeZone } : undefined) ?? '—';
 }

 export const ValveOpenDialog: React.FC<ValveOpenDialogProps> = ({ valve, open, onClose, onSubmit }) => {
@@ -34,6 +39,8 @@
   const [busy, setBusy] = useState(false);
   const [error, setError] = useState<string | null>(null);
   const dialogRef = useRef<HTMLDivElement>(null);
+  // State would let a second activation in the same batch through before the re-render.
+  const submitting = useRef(false);

   useEffect(() => {
     if (open) {
@@ -44,7 +51,10 @@
     // eslint-disable-next-line react-hooks/exhaustive-deps
   }, [open, valve.deviceEui]);

-  useModalFocus(dialogRef, open, onClose, 'input[type="number"]');
+  // A command in flight cannot be taken back here, so leaving must not look like a cancel.
+  const requestClose = () => { if (!submitting.current) onClose(); };
+  useModalFocus(dialogRef, open, requestClose, 'input[type="number"]');
+  const settle = useConfirmSettle(open ? valve.deviceEui : null);
   // An earlier open of this valve got no answer (from any surface): confirming stays
   // unavailable, also in a dialog that was already open when that happened.
   const openHeld = useValveOpenHeld(valve.deviceEui);
@@ -58,7 +68,8 @@
   const titleId = `valve-open-title-${valve.deviceEui}`;

   const handleSubmit = async () => {
-    if (!isValid || busy || isValveOpenHeld(valve.deviceEui)) return;
+    if (!isValid || submitting.current || isValveOpenHeld(valve.deviceEui)) return;
+    submitting.current = true;
     setBusy(true);
     setError(null);
     try {
@@ -67,12 +78,13 @@
     } catch {
       setError(t('openDialog.error'));
     } finally {
+      submitting.current = false;
       setBusy(false);
     }
   };

   return (
-    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4" onClick={onClose}>
+    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4" onClick={requestClose}>
       <div
         ref={dialogRef}
         tabIndex={-1}
@@ -88,7 +100,7 @@
           </h2>
           <button
             type="button"
-            onClick={onClose}
+            onClick={requestClose}
             disabled={busy}
             aria-label={tc('close')}
             className="-mr-1 -mt-1 flex h-11 w-11 shrink-0 items-center justify-center rounded-lg text-xl leading-none text-[var(--text-tertiary)] transition-colors hover:bg-[var(--secondary-bg)] hover:text-[var(--text)] disabled:cursor-not-allowed disabled:opacity-60"
@@ -150,7 +162,7 @@
         <div className="mt-5 flex justify-end gap-2">
           <button
             type="button"
-            onClick={onClose}
+            onClick={requestClose}
             disabled={busy}
             className="min-h-[44px] rounded-lg border border-[var(--border)] bg-[var(--card)] px-4 py-2 text-sm font-semibold text-[var(--text)] transition-colors hover:bg-[var(--secondary-bg)] disabled:cursor-not-allowed disabled:opacity-60"
           >
@@ -158,7 +170,8 @@
           </button>
           <button
             type="button"
-            onClick={handleSubmit}
+            onClick={event => { if (!settle.ignores(event)) void handleSubmit(); }}
+            style={settle.style}
             disabled={!isValid || busy || openHeld}
             className="flex min-h-[44px] items-center gap-2 rounded-lg bg-[var(--primary)] px-4 py-2 text-sm font-semibold text-[var(--on-primary)] transition-colors hover:bg-[var(--primary-hover)] disabled:cursor-not-allowed disabled:opacity-60"
           >
```

## Slice 2 code

```diff
--- b/web/react-gui/src/components/farming/valves/ValveServiceDialog.tsx
+++ c/web/react-gui/src/components/farming/valves/ValveServiceDialog.tsx
@@ -1,10 +1,12 @@
-import React, { useEffect, useState } from 'react';
+import React, { useEffect, useRef, useState } from 'react';
+import { useModalFocus } from '../../../hooks/useModalFocus';
 import useSWR from 'swr';
 import { useTranslation } from 'react-i18next';
 import type { StregaModel, ValveSummary } from '../../../types/farming';
 import { devicesAPI, stregaAPI } from '../../../services/api';
 import { holdValveOpen, isNoAnswerTimeout, isUnknownValveOutcome, isValveOpenHeld, useValveOpenHeld } from '../../../services/valveCommandHold';
 import { getRecognizedStregaModel, normaliseStregaModel } from './valveCardHelpers';
+import { useConfirmSettle } from './useConfirmSettle';

 export interface ValveServiceDialogProps {
   valve: ValveSummary;
@@ -76,6 +78,10 @@
   const [confirmCommand, setConfirmCommand] = useState<'timed' | 'partial' | 'flush' | null>(null);
   const [error, setError] = useState<string | null>(null);
   const [info, setInfo] = useState<string | null>(null);
+  const dialogRef = useRef<HTMLDivElement>(null);
+  const cancelRef = useRef<HTMLButtonElement>(null);
+  // State would let a second activation in the same batch through before the re-render.
+  const submitting = useRef(false);

   useEffect(() => {
     if (open) {
@@ -104,17 +110,15 @@
     // eslint-disable-next-line react-hooks/exhaustive-deps
   }, [open, device?.strega_model]);

+  // A command in flight cannot be taken back here, so leaving must not look like a cancel.
+  const requestClose = () => { if (!submitting.current) onClose(); };
+  useModalFocus(dialogRef, open, requestClose);
+  const settle = useConfirmSettle(open ? confirmCommand : null);
   useEffect(() => {
-    if (!open) return;
-    const handleKeyDown = (event: KeyboardEvent) => {
-      if (event.key === 'Escape') {
-        event.preventDefault();
-        onClose();
-      }
-    };
-    window.addEventListener('keydown', handleKeyDown);
-    return () => window.removeEventListener('keydown', handleKeyDown);
-  }, [open, onClose]);
+    if (confirmCommand) cancelRef.current?.focus();
+  }, [confirmCommand]);
+  // A confirmation covers the values it was raised for; editing one withdraws it.
+  const edit = <T,>(set: (value: T) => void) => (value: T) => { set(value); setConfirmCommand(null); };

   if (!open) return null;

@@ -136,6 +140,7 @@
   const isFlushPercentageValid = Number.isInteger(flushPercentage) && flushPercentage >= 1 && flushPercentage <= 100;

   const runCommand = async (key: CommandKey, opens: boolean, action: () => Promise<void>, pendingMessage: string, failedMessage: string) => {
+    if (submitting.current) return;
     // Re-checked at the moment of sending: a control enabled a moment ago must not send.
     if (opens && isValveOpenHeld(valve.deviceEui)) {
       setError(t('commandNoAnswer.open'));
@@ -143,6 +148,7 @@
       setConfirmCommand(null);
       return;
     }
+    submitting.current = true;
     setBusyCommand(key);
     setError(null);
     setInfo(null);
@@ -160,6 +166,7 @@
         setError(failedMessage);
       }
     } finally {
+      submitting.current = false;
       setBusyCommand(null);
       setConfirmCommand(null);
     }
@@ -259,8 +266,10 @@
   const busy = busyCommand !== null;

   return (
-    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4" onClick={onClose}>
+    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4" onClick={requestClose}>
       <div
+        ref={dialogRef}
+        tabIndex={-1}
         role="dialog"
         aria-modal="true"
         aria-labelledby={titleId}
@@ -274,9 +283,10 @@
           </div>
           <button
             type="button"
-            onClick={onClose}
+            onClick={requestClose}
+            disabled={busy}
             aria-label={tc('close')}
-            className="-mr-1 -mt-1 flex h-11 w-11 shrink-0 items-center justify-center rounded-lg text-xl leading-none text-[var(--text-tertiary)] transition-colors hover:bg-[var(--secondary-bg)] hover:text-[var(--text)]"
+            className="-mr-1 -mt-1 flex h-11 w-11 shrink-0 items-center justify-center rounded-lg text-xl leading-none text-[var(--text-tertiary)] transition-colors hover:bg-[var(--secondary-bg)] hover:text-[var(--text)] disabled:cursor-not-allowed disabled:opacity-60"
           >
             &times;
           </button>
@@ -409,7 +419,7 @@
             <select
               value={timedAction}
               disabled={busy}
-              onChange={(event) => setTimedAction(event.target.value as TimedActionDirection)}
+              onChange={(event) => edit(setTimedAction)(event.target.value as TimedActionDirection)}
               aria-label={t('serviceDialog.timed.label')}
               className="min-h-[44px] rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-sm text-[var(--text)]"
             >
@@ -419,7 +429,7 @@
             <select
               value={timedUnit}
               disabled={busy}
-              onChange={(event) => setTimedUnit(event.target.value as TimedActionUnit)}
+              onChange={(event) => edit(setTimedUnit)(event.target.value as TimedActionUnit)}
               aria-label={t('serviceDialog.timed.unitMinutes')}
               className="min-h-[44px] rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-sm text-[var(--text)]"
             >
@@ -439,7 +449,7 @@
                 value={timedAmountInput}
                 disabled={busy}
                 placeholder={t('serviceDialog.timed.amountLabel')}
-                onChange={(event) => setTimedAmountInput(event.target.value)}
+                onChange={(event) => edit(setTimedAmountInput)(event.target.value)}
                 aria-label={t('serviceDialog.timed.amountLabel')}
                 className="min-h-[44px] w-full rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-sm text-[var(--text)]"
               />
@@ -452,7 +462,8 @@
               <div className="mt-2 flex flex-wrap gap-2">
                 <button
                   type="button"
-                  onClick={sendTimedAction}
+                  onClick={event => { if (!settle.ignores(event)) sendTimedAction(); }}
+                  style={settle.style}
                   disabled={busy || (timedAction === 'OPEN' && openHeld)}
                   className="flex min-h-[44px] items-center gap-2 rounded-lg bg-[var(--warn-border)] px-4 py-2 text-sm font-semibold text-[var(--on-warn)] transition-colors disabled:cursor-not-allowed disabled:opacity-60"
                 >
@@ -461,6 +472,7 @@
                 </button>
                 <button
                   type="button"
+                  ref={cancelRef}
                   onClick={() => setConfirmCommand(null)}
                   disabled={busy}
                   className="min-h-[44px] rounded-lg border border-[var(--border)] bg-[var(--surface)] px-4 py-2 text-sm font-semibold text-[var(--text)] transition-colors hover:bg-[var(--secondary-bg)] disabled:cursor-not-allowed disabled:opacity-60"
@@ -489,7 +501,7 @@
             <select
               value={partialAction}
               disabled={busy || !isMotorized}
-              onChange={(event) => setPartialAction(event.target.value as TimedActionDirection)}
+              onChange={(event) => edit(setPartialAction)(event.target.value as TimedActionDirection)}
               aria-label={t('serviceDialog.partial.label')}
               className="min-h-[44px] rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-sm text-[var(--text)] disabled:opacity-60"
             >
@@ -509,7 +521,7 @@
                 inputMode="numeric"
                 value={partialPercentageInput}
                 disabled={busy || !isMotorized}
-                onChange={(event) => setPartialPercentageInput(event.target.value)}
+                onChange={(event) => edit(setPartialPercentageInput)(event.target.value)}
                 className="mt-1 min-h-[44px] w-full rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-sm text-[var(--text)] disabled:opacity-60"
               />
             </div>
@@ -521,7 +533,8 @@
               <div className="mt-2 flex flex-wrap gap-2">
                 <button
                   type="button"
-                  onClick={sendPartialOpening}
+                  onClick={event => { if (!settle.ignores(event)) sendPartialOpening(); }}
+                  style={settle.style}
                   disabled={busy || (partialAction === 'OPEN' && openHeld)}
                   className="flex min-h-[44px] items-center gap-2 rounded-lg bg-[var(--warn-border)] px-4 py-2 text-sm font-semibold text-[var(--on-warn)] transition-colors disabled:cursor-not-allowed disabled:opacity-60"
                 >
@@ -530,6 +543,7 @@
                 </button>
                 <button
                   type="button"
+                  ref={cancelRef}
                   onClick={() => setConfirmCommand(null)}
                   disabled={busy}
                   className="min-h-[44px] rounded-lg border border-[var(--border)] bg-[var(--surface)] px-4 py-2 text-sm font-semibold text-[var(--text)] transition-colors hover:bg-[var(--secondary-bg)] disabled:cursor-not-allowed disabled:opacity-60"
@@ -563,7 +577,7 @@
                 id={`service-flush-return-${eui}`}
                 value={flushReturnPosition}
                 disabled={busy || !isMotorized}
-                onChange={(event) => setFlushReturnPosition(event.target.value as TimedActionDirection)}
+                onChange={(event) => edit(setFlushReturnPosition)(event.target.value as TimedActionDirection)}
                 className="mt-1 min-h-[44px] w-full rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-sm text-[var(--text)] disabled:opacity-60"
               >
                 <option value="OPEN">{t('serviceDialog.flush.returnOpen')}</option>
@@ -583,7 +597,7 @@
                 inputMode="numeric"
                 value={flushPercentageInput}
                 disabled={busy || !isMotorized}
-                onChange={(event) => setFlushPercentageInput(event.target.value)}
+                onChange={(event) => edit(setFlushPercentageInput)(event.target.value)}
                 className="mt-1 min-h-[44px] w-full rounded-lg border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-sm text-[var(--text)] disabled:opacity-60"
               />
             </div>
@@ -595,7 +609,8 @@
               <div className="mt-2 flex flex-wrap gap-2">
                 <button
                   type="button"
-                  onClick={sendFlushing}
+                  onClick={event => { if (!settle.ignores(event)) sendFlushing(); }}
+                  style={settle.style}
                   disabled={busy || openHeld}
                   className="flex min-h-[44px] items-center gap-2 rounded-lg bg-[var(--warn-border)] px-4 py-2 text-sm font-semibold text-[var(--on-warn)] transition-colors disabled:cursor-not-allowed disabled:opacity-60"
                 >
@@ -604,6 +619,7 @@
                 </button>
                 <button
                   type="button"
+                  ref={cancelRef}
                   onClick={() => setConfirmCommand(null)}
                   disabled={busy}
                   className="min-h-[44px] rounded-lg border border-[var(--border)] bg-[var(--surface)] px-4 py-2 text-sm font-semibold text-[var(--text)] transition-colors hover:bg-[var(--secondary-bg)] disabled:cursor-not-allowed disabled:opacity-60"
--- b/web/react-gui/src/components/farming/valves/ValveSettingsDialog.tsx
+++ c/web/react-gui/src/components/farming/valves/ValveSettingsDialog.tsx
@@ -1,8 +1,10 @@
-import React, { useEffect, useState } from 'react';
+import React, { useEffect, useRef, useState } from 'react';
+import { useModalFocus } from '../../../hooks/useModalFocus';
 import { useTranslation } from 'react-i18next';
 import type { StregaGeneration, ValveSummary } from '../../../types/farming';
 import { devicesAPI, valvesAPI } from '../../../services/api';
 import { isNoAnswerTimeout } from '../../../services/valveCommandHold';
+import { useConfirmSettle } from './useConfirmSettle';

 export interface ValveSettingsDialogProps {
   valve: ValveSummary;
@@ -38,6 +40,10 @@
   const [error, setError] = useState<string | null>(null);
   const [confirmClose, setConfirmClose] = useState(false);
   const [closeDone, setCloseDone] = useState(false);
+  const dialogRef = useRef<HTMLDivElement>(null);
+  const cancelRef = useRef<HTMLButtonElement>(null);
+  // State would let a second activation in the same batch through before the re-render.
+  const submitting = useRef(false);

   useEffect(() => {
     if (open) {
@@ -53,17 +59,13 @@
     // eslint-disable-next-line react-hooks/exhaustive-deps
   }, [open, valve.deviceEui]);

+  // A request in flight cannot be taken back here, so leaving must not look like a cancel.
+  const requestClose = () => { if (!submitting.current) onClose(); };
+  useModalFocus(dialogRef, open, requestClose);
+  const settle = useConfirmSettle(open && confirmClose ? 'close' : null);
   useEffect(() => {
-    if (!open) return;
-    const handleKeyDown = (event: KeyboardEvent) => {
-      if (event.key === 'Escape') {
-        event.preventDefault();
-        onClose();
-      }
-    };
-    window.addEventListener('keydown', handleKeyDown);
-    return () => window.removeEventListener('keydown', handleKeyDown);
-  }, [open, onClose]);
+    if (confirmClose) cancelRef.current?.focus();
+  }, [confirmClose]);

   if (!open) return null;

@@ -77,7 +79,8 @@
   const titleId = `valve-settings-title-${valve.deviceEui}`;

   const handleSave = async () => {
-    if (!isFlowRateValid || busy) return;
+    if (!isFlowRateValid || submitting.current) return;
+    submitting.current = true;
     setBusy(true);
     setError(null);
     try {
@@ -94,6 +97,7 @@
     } catch {
       setError(t('settingsDialog.saveFailed'));
     } finally {
+      submitting.current = false;
       setBusy(false);
     }
   };
@@ -105,6 +109,8 @@
   // The dashboard's Cancel action does not help there -- it flushes the ChirpStack queue and
   // marks local state, it never sends a close downlink. Hence: settings-only, two-step.
   const handleClose = async () => {
+    if (submitting.current) return;
+    submitting.current = true;
     setBusy(true);
     setError(null);
     try {
@@ -116,13 +122,16 @@
       // No answer is not "not sent". Close is never held: closing twice does no harm.
       setError(t(isNoAnswerTimeout(err) ? 'commandNoAnswer.close' : 'settingsDialog.closeFailed'));
     } finally {
+      submitting.current = false;
       setBusy(false);
     }
   };

   return (
-    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4" onClick={onClose}>
+    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4" onClick={requestClose}>
       <div
+        ref={dialogRef}
+        tabIndex={-1}
         role="dialog"
         aria-modal="true"
         aria-labelledby={titleId}
@@ -133,7 +142,7 @@
           <h2 id={titleId} className="text-lg font-semibold text-[var(--text)]">{t('settingsDialog.title', { name: valve.name })}</h2>
           <button
             type="button"
-            onClick={onClose}
+            onClick={requestClose}
             disabled={busy}
             aria-label={tc('close')}
             className="-mr-1 -mt-1 flex h-11 w-11 shrink-0 items-center justify-center rounded-lg text-xl leading-none text-[var(--text-tertiary)] transition-colors hover:bg-[var(--secondary-bg)] hover:text-[var(--text)] disabled:cursor-not-allowed disabled:opacity-60"
@@ -233,7 +242,8 @@
             <div className="mt-2 flex flex-wrap gap-2">
               <button
                 type="button"
-                onClick={() => void handleClose()}
+                onClick={event => { if (!settle.ignores(event)) void handleClose(); }}
+                style={settle.style}
                 disabled={busy}
                 className="flex min-h-[44px] items-center gap-2 rounded-lg bg-[var(--warn-border)] px-4 py-2 text-sm font-semibold text-[var(--on-warn)] transition-colors disabled:cursor-not-allowed disabled:opacity-60"
               >
@@ -241,6 +251,7 @@
                 {t('settingsDialog.closeConfirm')}
               </button>
               <button
+                ref={cancelRef}
                 type="button"
                 onClick={() => setConfirmClose(false)}
                 disabled={busy}
```
