import type { Ref } from "vue";
import type { CachedNote, NoteMeta, NoteResponse, PendingOp, RenameResponse } from "../types";
import { t } from "../i18n";
import { newerTs, normalizeCollection, normalizeTs, splitNoteKey, toMeta } from "./notesModel";
import { editHeaders, notePathApi, renameNotePathApi, starNotePathApi } from "./notesApi";

interface NotesSyncDeps {
  selectedKey: Ref<string>;
  currentContent: Ref<string>;
  currentUpdatedAt: Ref<string | null>;
  dirty: Ref<boolean>;
  notes: Ref<NoteMeta[]>;
  online: Ref<boolean>;
  syncing: Ref<boolean>;
  getCachedNote: (key: string) => Promise<CachedNote | undefined>;
  getAllCachedNotes: () => Promise<CachedNote[]>;
  putCachedNote: (note: CachedNote) => Promise<IDBValidKey>;
  deleteCachedNote: (key: string) => Promise<void>;
  getPendingOps: () => Promise<PendingOp[]>;
  updatePendingOps: (
    mutate: (ops: PendingOp[]) => PendingOp[],
    deletedKey?: string,
  ) => Promise<void>;
  withPendingOpsLock: (task: () => Promise<void>, signal: AbortSignal) => Promise<void>;
  queueWrite: (task: () => Promise<unknown>) => Promise<unknown>;
  flushPendingWrites: () => Promise<void>;
  refreshStateFromCache: () => Promise<void>;
  isActiveNoteLocallyDirty: (key: string) => boolean;
  isServerBacked: (note?: CachedNote | null) => boolean;
  samePendingOp: (a: PendingOp, b: PendingOp) => boolean;
  retargetPendingKey: (ops: PendingOp[], fromKey: string, toKey: string) => PendingOp[];
  normalizeTs: (value?: string | null) => string;
  tsMs: (value?: string | null) => number;
  apiFetch: typeof import("./notesApi").apiFetch;
  isNotFoundError: (err: unknown) => boolean;
  resetWsFailuresAndReconnect: () => void;
  updateSyncStatus: () => void;
  clearSyncRetry: () => void;
  clearSyncError: () => void;
  handleSyncFailure: (err: unknown, fallback: string) => void;
}

interface ServerNoteMeta {
  key: string;
  title: string;
  collection?: string;
  updatedAt: string;
  starred?: boolean;
}

function normalizeServerNote(note: NoteResponse): CachedNote {
  const collection = normalizeCollection(note.collection);
  const title = note.title.trim();

  return {
    key: note.key.trim(),
    title,
    collection,
    content: note.content,
    updatedAt: normalizeTs(note.updatedAt),
    dirty: false,
    starred: Boolean(note.starred),
    existsOnServer: true,
  };
}

function normalizeServerMeta(meta: ServerNoteMeta): NoteMeta {
  const collection = normalizeCollection(meta.collection);
  const title = meta.title.trim();

  return {
    key: meta.key.trim(),
    title,
    collection,
    updatedAt: normalizeTs(meta.updatedAt),
    dirty: false,
    starred: Boolean(meta.starred),
  };
}

export function createNotesSync(deps: NotesSyncDeps) {
  let syncInFlight: Promise<void> | null = null;
  let pushQueue: Promise<void> = Promise.resolve();
  const activeSaves = new Set<Promise<void>>();
  let stopped = true;
  let pendingOpsLock = new AbortController();

  const mutatePendingOps = async (
    mutator: (ops: PendingOp[]) => PendingOp[],
    deletedKey?: string,
  ) => {
    await deps.queueWrite(async () => {
      await deps.updatePendingOps(mutator, deletedKey);
    });
  };

  const removePendingOp = async (op: PendingOp) => {
    await mutatePendingOps((ops) => {
      const idx = ops.findIndex((candidate) => deps.samePendingOp(candidate, op));
      if (idx === -1) return ops;
      const next = [...ops];
      next.splice(idx, 1);
      return next;
    });
  };

  const applyWriteResult = async (sent: CachedNote, saved: CachedNote | null) => {
    await deps.flushPendingWrites();
    await deps.queueWrite(async () => {
      const current = await deps.getCachedNote(sent.key);
      if (!current) return;

      const laterEdit = deps.tsMs(current.updatedAt) > deps.tsMs(sent.updatedAt);
      if (laterEdit && (!current.dirty || !saved)) return;

      const result =
        laterEdit && saved && deps.tsMs(current.updatedAt) > deps.tsMs(saved.updatedAt)
          ? { ...saved, content: current.content, updatedAt: current.updatedAt, dirty: true }
          : saved;
      if (result?.key !== sent.key) await deps.deleteCachedNote(sent.key);
      if (result) await deps.putCachedNote(result);

      if (deps.selectedKey.value === sent.key) {
        const typing =
          deps.dirty.value && deps.tsMs(deps.currentUpdatedAt.value) > deps.tsMs(current.updatedAt);
        if (typing) return;
        deps.selectedKey.value = result?.key ?? "";
        deps.currentContent.value = result?.content ?? "";
        deps.currentUpdatedAt.value = result?.updatedAt ?? null;
        deps.dirty.value = Boolean(result?.dirty);
      }

      const meta = deps.notes.value.find((note) => note.key === sent.key);
      if (result && meta) Object.assign(meta, toMeta(result));
    });
    if (saved?.key !== sent.key || saved.content !== sent.content) {
      await deps.refreshStateFromCache();
    }
  };

  const pushDirtyNote = async (key: string) => {
    const local = await deps.getCachedNote(key);
    if (!local?.dirty) return;
    const pending = await deps.getPendingOps();
    if (pending.some((op) => op.type === "rename" && op.newKey === key)) return;

    const { title, collection, content, updatedAt } = local;
    const create = local.existsOnServer === false;
    const res = await deps.apiFetch(create ? "/client-api/notes" : notePathApi(title, collection), {
      method: create ? "POST" : "PUT",
      headers: editHeaders(updatedAt),
      body: JSON.stringify(create ? { title, collection, content } : { content }),
    });
    deps.resetWsFailuresAndReconnect();

    const saved =
      res.status === 204 ? null : normalizeServerNote((await res.json()) as NoteResponse);
    await applyWriteResult(local, saved);
    if (saved && saved.key !== key) {
      await mutatePendingOps((ops) => deps.retargetPendingKey(ops, key, saved.key));
    }
  };

  const runPushDirtyNote = (key: string) => {
    const task = pushQueue.then(() => pushDirtyNote(key));
    pushQueue = task.catch(() => undefined);
    return task;
  };

  const processPendingOps = async () => {
    while (!stopped) {
      const [op] = await deps.getPendingOps();
      if (!op) return;

      if (op.type === "delete") {
        if (!op.editedAt) {
          await removePendingOp(op);
          continue;
        }
        const { title, collection } = splitNoteKey(op.key);
        try {
          await deps.apiFetch(notePathApi(title, collection), {
            method: "DELETE",
            headers: editHeaders(op.editedAt),
          });
        } catch (err: unknown) {
          if (!deps.isNotFoundError(err)) throw err;
        }
        deps.resetWsFailuresAndReconnect();
        await removePendingOp(op);
        continue;
      }

      if (op.type === "star") {
        const { title, collection } = splitNoteKey(op.key);
        try {
          await deps.apiFetch(starNotePathApi(title, collection), {
            method: "PUT",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ starred: op.starred }),
          });
          deps.resetWsFailuresAndReconnect();
        } catch (err: unknown) {
          if (!deps.isNotFoundError(err)) throw err;
        }
        await removePendingOp(op);
        continue;
      }

      const oldRef = splitNoteKey(op.oldKey);
      const newRef = splitNoteKey(op.newKey);

      await deps.flushPendingWrites();
      const local = await deps.getCachedNote(op.newKey);
      const editedAt = local?.dirty ? newerTs(local.updatedAt, op.editedAt) : op.editedAt;
      if (!editedAt) {
        if (local) await applyWriteResult(local, null);
        await removePendingOp(op);
        continue;
      }
      let res: Response;
      try {
        res = await deps.apiFetch(renameNotePathApi(oldRef.title, oldRef.collection), {
          method: "PUT",
          headers: editHeaders(editedAt),
          body: JSON.stringify({
            newTitle: newRef.title,
            newCollection: newRef.collection,
            content: local?.dirty ? local.content : undefined,
          }),
        });
      } catch (err: unknown) {
        if (!deps.isNotFoundError(err)) throw err;

        await deps.queueWrite(async () => {
          const latest = await deps.getCachedNote(op.newKey);
          if (!latest) return;
          await deps.putCachedNote({
            ...latest,
            updatedAt: newerTs(latest.updatedAt, editedAt),
            dirty: true,
            existsOnServer: false,
          });
        });
        await removePendingOp(op);
        continue;
      }
      deps.resetWsFailuresAndReconnect();

      if (res.status === 204) {
        if (local) await applyWriteResult(local, null);
        await removePendingOp(op);
        continue;
      }

      const payload = normalizeServerNote((await res.json()) as RenameResponse);
      const serverKey = payload.key;
      const queuedRename = (await deps.getPendingOps()).find(
        (candidate) => candidate.type === "rename" && candidate.oldKey === op.oldKey,
      );

      if (queuedRename?.type === "rename" && !deps.samePendingOp(queuedRename, op)) {
        const desiredKey = queuedRename.newKey;
        const desiredLocal = await deps.getCachedNote(desiredKey);
        if (desiredLocal) {
          await deps.queueWrite(async () => {
            await deps.putCachedNote({ ...desiredLocal, existsOnServer: true });
          });
        }

        await mutatePendingOps((ops) => {
          const next = ops.filter(
            (candidate) => !(candidate.type === "rename" && candidate.oldKey === op.oldKey),
          );
          next.unshift({ ...queuedRename, oldKey: serverKey });
          return next;
        });
        continue;
      }

      if (local) await applyWriteResult(local, payload);

      await mutatePendingOps((ops) => {
        const idx = ops.findIndex((candidate) => deps.samePendingOp(candidate, op));
        if (idx === -1) {
          // A local delete can replace the in-flight rename with a delete of its original key.
          return ops.map((candidate) =>
            candidate.type === "delete" && candidate.key === op.oldKey
              ? { ...candidate, key: serverKey }
              : candidate,
          );
        }

        const next = [...ops];
        next.splice(idx, 1);

        if (serverKey !== op.newKey) {
          return deps.retargetPendingKey(next, op.newKey, serverKey);
        }

        return next;
      });
    }
  };

  const saveCurrent = async () => {
    if (stopped || !deps.selectedKey.value || !deps.currentUpdatedAt.value || !deps.dirty.value)
      return;

    const keyAtStart = deps.selectedKey.value;
    const contentAtStart = deps.currentContent.value;
    const updatedAtStart = deps.currentUpdatedAt.value;
    const metaAtStart = deps.notes.value.find((note) => note.key === keyAtStart);

    const task = (async () => {
      await deps.flushPendingWrites();
      const existing = await deps.getCachedNote(keyAtStart);
      if (
        !existing &&
        deps.selectedKey.value === keyAtStart &&
        deps.dirty.value &&
        deps.currentUpdatedAt.value === updatedAtStart
      ) {
        const fallback = splitNoteKey(keyAtStart);
        await deps.putCachedNote({
          key: keyAtStart,
          title: metaAtStart?.title || fallback.title,
          collection: metaAtStart?.collection || fallback.collection,
          content: contentAtStart,
          updatedAt: updatedAtStart,
          dirty: true,
          starred: metaAtStart?.starred,
        });
      }

      if (!deps.online.value) {
        deps.updateSyncStatus();
        return;
      }

      deps.syncing.value = true;
      deps.updateSyncStatus();
      try {
        await runPushDirtyNote(keyAtStart);
        deps.clearSyncError();
      } catch (err: unknown) {
        deps.handleSyncFailure(err, t("couldNotSaveNote"));
        throw err;
      } finally {
        deps.syncing.value = false;
        deps.updateSyncStatus();
      }
    })();

    activeSaves.add(task);
    try {
      await task;
    } finally {
      activeSaves.delete(task);
    }
  };

  const syncWithServer = async () => {
    if (stopped) return;
    if (syncInFlight) return syncInFlight;

    syncInFlight = (async () => {
      if (!deps.online.value) {
        deps.updateSyncStatus();
        return;
      }

      await deps.flushPendingWrites();
      deps.syncing.value = true;
      deps.updateSyncStatus();

      try {
        const localNotes = await deps.getAllCachedNotes();
        for (const local of localNotes) {
          if (!local.dirty || local.existsOnServer !== false) continue;
          await runPushDirtyNote(local.key);
        }

        await deps.withPendingOpsLock(processPendingOps, pendingOpsLock.signal);
        if (stopped) return;

        for (const local of await deps.getAllCachedNotes()) {
          if (!local.dirty) continue;
          await runPushDirtyNote(local.key);
        }

        const metaRes = await deps.apiFetch("/client-api/notes");
        const serverMetas = ((await metaRes.json()) as ServerNoteMeta[]).map(normalizeServerMeta);
        const currentLocalMap = new Map((await deps.getAllCachedNotes()).map((n) => [n.key, n]));
        const serverKeys = new Set(serverMetas.map((n) => n.key));

        for (const local of currentLocalMap.values()) {
          if (local.dirty || !deps.isServerBacked(local) || serverKeys.has(local.key)) continue;

          let deleted = false;
          await deps.queueWrite(async () => {
            const latest = await deps.getCachedNote(local.key);
            if (latest?.dirty || deps.isActiveNoteLocallyDirty(local.key)) return;
            await deps.deleteCachedNote(local.key);
            deleted = true;
          });
          if (!deleted) continue;

          if (deps.selectedKey.value === local.key) {
            deps.selectedKey.value = "";
            deps.currentContent.value = "";
            deps.currentUpdatedAt.value = null;
            deps.dirty.value = false;
          }
        }

        for (const serverMeta of serverMetas) {
          const local = currentLocalMap.get(serverMeta.key);
          const serverTs = deps.tsMs(serverMeta.updatedAt);
          const localTs = local ? deps.tsMs(local.updatedAt) : 0;
          const isActiveAndDirty = deps.isActiveNoteLocallyDirty(serverMeta.key);
          const shouldPull = !isActiveAndDirty && (!local || (!local.dirty && serverTs > localTs));

          if (local && local.starred !== serverMeta.starred) {
            await deps.putCachedNote({
              ...local,
              starred: Boolean(serverMeta.starred),
              existsOnServer: true,
            });
          }

          if (!shouldPull) continue;

          let noteRes: Response;
          try {
            noteRes = await deps.apiFetch(notePathApi(serverMeta.title, serverMeta.collection));
          } catch (err: unknown) {
            if (deps.isNotFoundError(err)) continue;
            throw err;
          }
          const serverNote = normalizeServerNote((await noteRes.json()) as NoteResponse);
          const latestLocal = await deps.getCachedNote(serverMeta.key);
          if (latestLocal?.dirty || deps.isActiveNoteLocallyDirty(serverMeta.key)) continue;
          if (latestLocal && deps.tsMs(latestLocal.updatedAt) > deps.tsMs(serverNote.updatedAt))
            continue;

          await deps.putCachedNote({
            ...serverNote,
            updatedAt: deps.normalizeTs(serverNote.updatedAt || serverMeta.updatedAt),
            dirty: false,
            starred: Boolean(serverNote.starred ?? serverMeta.starred),
            existsOnServer: true,
          });
        }

        await deps.refreshStateFromCache();
        deps.clearSyncRetry();
        deps.clearSyncError();
      } catch (err: unknown) {
        if (!stopped) deps.handleSyncFailure(err, t("couldNotSync"));
      } finally {
        deps.syncing.value = false;
        deps.updateSyncStatus();
      }
    })();

    try {
      await syncInFlight;
    } finally {
      syncInFlight = null;
    }
  };

  const start = () => {
    pendingOpsLock = new AbortController();
    stopped = false;
  };

  const stop = async () => {
    stopped = true;
    pendingOpsLock.abort();
    await Promise.allSettled(Array.from(activeSaves));
    await syncInFlight;
    await pushQueue;
  };

  return {
    mutatePendingOps,
    saveCurrent,
    syncWithServer,
    start,
    stop,
  };
}
