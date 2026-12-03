export type PlaceVersion = string | null;

interface BrowserPlace {
  value: string;
  writer: string;
  sequence: number;
}

interface PlaceWrite extends BrowserPlace {
  slot: string;
  expected: PlaceVersion;
}

interface WriteResult {
  saved: boolean;
  current: PlaceVersion;
  committed?: boolean;
}

const storeName = 'places';
const draftPrefix = (slot: string) => 'osi-farm.pending.' + slot + ':';

function requestResult<T>(request: IDBRequest<T>): Promise<T> {
  return new Promise((resolve, reject) => {
    request.onsuccess = () => resolve(request.result);
    request.onerror = () => reject(request.error);
  });
}

export function browserPlaces(slots: readonly string[], changed: (slot: string) => void) {
  let connection: Promise<IDBDatabase> | undefined;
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

  async function commit(write: PlaceWrite): Promise<WriteResult> {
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
          const sameCheckpoint = sameWriter && record.sequence === write.sequence;
          const canSave = sameWriter ? record.sequence < write.sequence : current === write.expected;
          result = {saved: sameCheckpoint || canSave, current, committed: canSave};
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
    const result = await commit(write);
    // Draft keys belong to one checkpoint. Owners and recovering tabs can finish the same draft safely.
    try { localStorage.removeItem(key); } catch { /* The committed checkpoint remains valid. */ }
    return result;
  }

  async function recover() {
    const keys = (() => {
      try { return Object.keys(localStorage).filter(key => slots.some(slot => key.startsWith(draftPrefix(slot)))); }
      catch { return []; }
    })();
    for (const key of keys) {
      try {
        const raw = localStorage.getItem(key);
        if (raw === null) continue;
        const write: PlaceWrite = JSON.parse(raw);
        if (slots.includes(write.slot) && key === draftPrefix(write.slot) + write.writer + '.' + write.sequence) {
          await resolveDraft(key, write);
          changed(write.slot);
        }
      } catch { /* Retry an uncommitted draft on the next load. */ }
    }
  }

  function write(checkpoint: PlaceWrite, atExit: boolean) {
    if (!atExit) return commit(checkpoint);
    const key = draftPrefix(checkpoint.slot) + checkpoint.writer + '.' + checkpoint.sequence;
    try {
      // The document can be destroyed before the transaction's read finishes.
      localStorage.setItem(key, JSON.stringify(checkpoint));
    } catch { return commit(checkpoint); }
    return resolveDraft(key, checkpoint);
  }

  window.addEventListener('storage', event => {
    if (event.key === null) for (const slot of slots) changed(slot);
    else if (slots.includes(event.key)) changed(event.key);
    else if (event.newValue !== null && slots.some(slot => event.key!.startsWith(draftPrefix(slot)))) void recover();
  });
  return {read, write, recover};
}
