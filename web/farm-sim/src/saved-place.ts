export type PlaceVersion = string | null;

interface BrowserPlace {
  value: string;
  writer: string;
  sequence: number;
}

interface PlaceWrite extends BrowserPlace {
  slot: string;
  expected?: PlaceVersion;
}

export interface RecoveryReplay {
  key: string;
  stamp: string;
  story: boolean;
  olderBuild: boolean;
  replay: string;
}

interface WriteResult {
  saved: boolean;
  current: PlaceVersion;
  committed?: boolean;
  superseded?: boolean;
}

const storeName = 'places';
const draftNamespace = 'osi-farm.pending.osi-farm.place.';
const draftPrefix = (slot: string) => 'osi-farm.pending.' + slot + ':';

function requestResult<T>(request: IDBRequest<T>): Promise<T> {
  return new Promise((resolve, reject) => {
    request.onsuccess = () => resolve(request.result);
    request.onerror = () => reject(request.error);
  });
}

export function browserPlaces(slots: readonly string[], changed: (slot: string) => void) {
  let connection: Promise<IDBDatabase> | undefined;
  const stagedDrafts = new Set<string>();
  let channel: BroadcastChannel | undefined;
  try {
    channel = new BroadcastChannel('osi-farm.saved-places');
    channel.onmessage = event => {
      if (slots.includes(event.data?.slot)) changed(event.data.slot);
    };
  } catch { /* Review and resume still read the current slot directly. */ }

  function open() {
    if (!connection) {
      const request = indexedDB.open('osi-farm', 1);
      request.onupgradeneeded = () => request.result.createObjectStore(storeName);
      connection = requestResult(request).then(db => {
        db.onclose = () => { connection = undefined; };
        db.onversionchange = () => { db.close(); connection = undefined; };
        return db;
      }, error => {
        connection = undefined;
        throw error;
      });
    }
    return connection;
  }

  async function read(slot: string): Promise<PlaceVersion> {
    const db = await open();
    const record = await requestResult<BrowserPlace | undefined>(db.transaction(storeName).objectStore(storeName).get(slot));
    return record?.value ?? localStorage.getItem(slot);
  }

  async function commit(write: PlaceWrite, draftKey?: string): Promise<WriteResult> {
    const db = await open();
    const result = await new Promise<WriteResult>((resolve, reject) => {
      const tx = db.transaction(storeName, 'readwrite', {durability: 'strict'});
      const store = tx.objectStore(storeName);
      const request = store.get(write.slot);
      let result: WriteResult;
      tx.oncomplete = () => resolve(result);
      tx.onabort = () => reject(tx.error);
      request.onsuccess = () => {
        try {
          const record: BrowserPlace | undefined = request.result;
          const current = record?.value ?? localStorage.getItem(write.slot);
          const sameWriter = record?.writer === write.writer;
          if (sameWriter && record.sequence === write.sequence && record.value === write.value) {
            result = {saved: true, current};
            return;
          }
          if (draftKey !== undefined && readDraft(draftKey)?.expected !== write.expected) {
            result = {saved: false, current};
            return;
          }
          const canSave = sameWriter ? record.sequence < write.sequence : current === write.expected;
          result = {saved: canSave, current, committed: canSave,
            superseded: sameWriter && record.sequence > write.sequence};
          if (canSave) store.put({value: write.value, writer: write.writer, sequence: write.sequence}, write.slot);
        } catch (error) {
          tx.abort();
          reject(error);
        }
      };
    });
    if (result.committed) channel?.postMessage({slot: write.slot, writer: write.writer, sequence: write.sequence});
    return result;
  }

  async function resolveDraft(key: string, write: PlaceWrite) {
    const result = await commit(write, key);
    try {
      if (result.saved || result.superseded) discard(key);
      else if (localStorage.getItem(key) !== null) {
        // A rejected draft can be exported, even if the slot is later cleared.
        const {expected: _expected, ...recovery} = write;
        localStorage.setItem(key, JSON.stringify(recovery));
      }
    } catch { /* The original draft remains available if the browser refused the update. */ }
    return result;
  }

  function draftKeys() {
    try { return Object.keys(localStorage).filter(key => key.startsWith(draftNamespace)); }
    catch { return []; }
  }

  function readDraft(key: string): PlaceWrite | undefined {
    const raw = localStorage.getItem(key);
    if (!raw) return;
    const write: PlaceWrite = JSON.parse(raw);
    if (typeof write.slot === 'string' && typeof write.writer === 'string' && Number.isSafeInteger(write.sequence)
      && key === draftPrefix(write.slot) + write.writer + '.' + write.sequence) return write;
  }

  function discard(key: string) {
    localStorage.removeItem(key);
    stagedDrafts.delete(key);
  }

  function preserveDrafts(slot: string, writer: string) {
    const prefix = draftPrefix(slot) + writer + '.';
    // Only this game instance stages drafts with the active writer's ID.
    // A blocked read must reach the confirmation instead of looking like an empty store.
    for (const key of stagedDrafts) {
      if (!key.startsWith(prefix)) continue;
      const draft = readDraft(key);
      if (!draft) {
        stagedDrafts.delete(key);
        continue;
      }
      if (draft.expected === undefined) continue;
      const {expected: _expected, ...recovery} = draft;
      localStorage.setItem(key, JSON.stringify(recovery));
    }
  }

  async function recover() {
    for (const key of draftKeys()) {
      if (!slots.some(slot => key.startsWith(draftPrefix(slot)))) continue;
      try {
        const write = readDraft(key);
        if (write?.expected !== undefined && slots.includes(write.slot)) {
          await resolveDraft(key, write);
          changed(write.slot);
        }
      } catch { /* Retry an uncommitted draft on the next load. */ }
    }
  }

  function stage(checkpoint: PlaceWrite) {
    const prefix = draftPrefix(checkpoint.slot) + checkpoint.writer + '.';
    const key = prefix + checkpoint.sequence;
    localStorage.setItem(key, JSON.stringify(checkpoint));
    stagedDrafts.add(key);
    try {
      for (const other of draftKeys()) {
        if (other.startsWith(prefix) && Number(other.slice(prefix.length)) < checkpoint.sequence) {
          discard(other);
        }
      }
    } catch { /* A failure here leaves the new draft and its predecessor available. */ }
    return key;
  }

  function write(checkpoint: PlaceWrite, atExit: boolean) {
    if (!atExit) return commit(checkpoint);
    let key: string;
    try {
      // The document can be destroyed before the transaction's read finishes.
      key = stage(checkpoint);
    } catch { return commit(checkpoint); }
    return resolveDraft(key, checkpoint);
  }

  function drafts(): RecoveryReplay[] {
    return draftKeys().flatMap(key => {
      try {
        const write = readDraft(key);
        if (!write) return [];
        const {stamp, replay} = JSON.parse(write.value);
        if (typeof stamp !== 'string' || typeof replay?.header?.build !== 'string') return [];
        return [{key, stamp, replay: JSON.stringify(replay), story: write.slot.endsWith('.blue-crate'),
          olderBuild: !slots.includes(write.slot)}];
      } catch { return []; }
    });
  }

  window.addEventListener('storage', event => {
    if (event.key === null) for (const slot of slots) changed(slot);
    else if (slots.includes(event.key)) changed(event.key);
    else if (event.newValue !== null && slots.some(slot => event.key!.startsWith(draftPrefix(slot)))) void recover();
  });
  return {read, write, recover, stage, drafts, preserveDrafts, discard};
}
