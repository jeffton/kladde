import { ref } from "vue";
import { describe, expect, test } from "vite-plus/test";
import type { CachedNote, NoteMeta, PendingOp } from "../types";
import { ApiError, isNotFoundError } from "./notesApi";
import { createNotesSync } from "./notesSync";
import { isServerBacked, normalizeTs, retargetPendingKey, samePendingOp, tsMs } from "./notesModel";

const UPDATED_AT = "2026-07-17T10:00:00.000Z";

function jsonResponse(data: unknown, status = 200): Response {
  return new Response(JSON.stringify(data), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

function requestUrl(input: RequestInfo | URL): string {
  if (typeof input === "string") return input;
  return input instanceof URL ? input.href : input.url;
}

function makeHarness(initialNotes: CachedNote[] = [], initialOps: PendingOp[] = []) {
  const cache = new Map(initialNotes.map((note) => [note.key, { ...note }]));
  const pendingOps = ref<PendingOp[]>([...initialOps]);
  const selectedKey = ref("");
  const currentContent = ref("");
  const currentUpdatedAt = ref<string | null>(null);
  const dirty = ref(false);
  const notes = ref<NoteMeta[]>(
    initialNotes.map(({ content: _content, ...note }) => ({ ...note })),
  );
  const online = ref(true);
  const syncing = ref(false);
  const failures: unknown[] = [];
  const requests: Array<{ url: string; init?: RequestInit }> = [];
  let apiHandler = async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    requests.push({ url: requestUrl(input), init });
    if (requestUrl(input) === "/client-api/notes") return jsonResponse([]);
    return jsonResponse({});
  };

  const controller = createNotesSync({
    selectedKey,
    currentContent,
    currentUpdatedAt,
    dirty,
    notes,
    online,
    syncing,
    getCachedNote: async (key) => {
      const note = cache.get(key);
      return note ? { ...note } : undefined;
    },
    getAllCachedNotes: async () => Array.from(cache.values(), (note) => ({ ...note })),
    putCachedNote: async (note) => {
      cache.set(note.key, { ...note });
      return note.key;
    },
    deleteCachedNote: async (key) => {
      cache.delete(key);
    },
    getPendingOps: async () => pendingOps.value,
    updatePendingOps: async (mutate, deletedKey) => {
      pendingOps.value = mutate([...pendingOps.value]);
      if (deletedKey !== undefined) cache.delete(deletedKey);
    },
    withPendingOpsLock: async (task) => task(),
    queueWrite: async (task) => task(),
    flushPendingWrites: async () => undefined,
    refreshStateFromCache: async () => undefined,
    isActiveNoteLocallyDirty: (key) => selectedKey.value === key && dirty.value,
    isServerBacked,
    samePendingOp,
    retargetPendingKey,
    normalizeTs,
    tsMs,
    apiFetch: (input, init) => apiHandler(input, init),
    isNotFoundError,
    resetWsFailuresAndReconnect: () => undefined,
    updateSyncStatus: () => undefined,
    clearSyncRetry: () => undefined,
    clearSyncError: () => undefined,
    handleSyncFailure: (err) => failures.push(err),
  });

  controller.start();

  return {
    cache,
    controller,
    currentContent,
    currentUpdatedAt,
    dirty,
    failures,
    pendingOps,
    requests,
    selectedKey,
    setApiHandler(handler: typeof apiHandler) {
      apiHandler = handler;
    },
  };
}

describe("notes synchronization", () => {
  test("creates local-only notes before processing dependent star operations", async () => {
    const note: CachedNote = {
      key: "draft",
      title: "draft",
      collection: "",
      content: "local",
      updatedAt: UPDATED_AT,
      dirty: true,
      existsOnServer: false,
    };
    const harness = makeHarness([note], [{ type: "star", key: "draft", starred: true }]);

    harness.setApiHandler(async (input, init) => {
      const url = requestUrl(input);
      harness.requests.push({ url, init });
      if (url === "/client-api/notes" && init?.method === "POST") {
        return jsonResponse(
          { ...note, dirty: undefined, starred: false, updatedAt: UPDATED_AT },
          201,
        );
      }
      if (url.endsWith("/star")) return jsonResponse({ starred: true });
      if (url === "/client-api/notes") {
        return jsonResponse([{ ...note, starred: true, updatedAt: UPDATED_AT }]);
      }
      throw new Error(`unexpected request: ${url}`);
    });

    await harness.controller.syncWithServer();

    expect(new Headers(harness.requests[0].init?.headers).get("X-Kladde-Edited-At")).toBe(
      UPDATED_AT,
    );
    expect(harness.requests.map(({ url, init }) => `${init?.method || "GET"} ${url}`)).toEqual([
      "POST /client-api/notes",
      "PUT /client-api/notes/draft/star",
      "GET /client-api/notes",
    ]);
    expect(harness.pendingOps.value).toEqual([]);
    expect(harness.cache.get("draft")?.dirty).toBe(false);
  });

  test("saves the captured note from cache when selection changes during a flush", async () => {
    const note: CachedNote = {
      key: "a",
      title: "a",
      collection: "",
      content: "A draft",
      updatedAt: UPDATED_AT,
      dirty: true,
      existsOnServer: true,
    };
    const harness = makeHarness([note]);
    harness.selectedKey.value = "a";
    harness.currentContent.value = "A draft";
    harness.currentUpdatedAt.value = UPDATED_AT;
    harness.dirty.value = true;

    harness.setApiHandler(async (input, init) => {
      harness.requests.push({ url: requestUrl(input), init });
      return jsonResponse({ ...note, starred: false });
    });

    const save = harness.controller.saveCurrent();
    harness.selectedKey.value = "b";
    harness.currentContent.value = "B draft";
    await save;

    const requestBody = harness.requests[0]?.init?.body;
    expect(typeof requestBody).toBe("string");
    const body = JSON.parse(requestBody as string) as { content: string };
    expect(body.content).toBe("A draft");
    expect(harness.cache.get("a")?.content).toBe("A draft");
  });

  test("persists the captured draft before pushing when the cache entry is missing", async () => {
    const harness = makeHarness();
    harness.selectedKey.value = "draft";
    harness.currentContent.value = "uncached draft";
    harness.currentUpdatedAt.value = UPDATED_AT;
    harness.dirty.value = true;

    harness.setApiHandler(async (input, init) => {
      harness.requests.push({ url: requestUrl(input), init });
      return jsonResponse({
        key: "draft",
        title: "draft",
        collection: "",
        content: "uncached draft",
        updatedAt: UPDATED_AT,
        starred: false,
      });
    });

    await harness.controller.saveCurrent();

    const requestBody = harness.requests[0]?.init?.body;
    expect(typeof requestBody).toBe("string");
    expect(JSON.parse(requestBody as string)).toEqual({ content: "uncached draft" });
    expect(harness.cache.get("draft")?.content).toBe("uncached draft");
    expect(harness.cache.get("draft")?.dirty).toBe(false);
  });

  const draft: CachedNote = {
    key: "list",
    title: "list",
    collection: "",
    content: "offline",
    updatedAt: UPDATED_AT,
    dirty: true,
    existsOnServer: true,
  };
  const winner = {
    ...draft,
    content: "newer",
    updatedAt: "2026-07-17T10:01:00.001Z",
    dirty: false,
  };

  function activeDraft(ops: PendingOp[] = []) {
    const harness = makeHarness([draft], ops);
    harness.selectedKey.value = draft.key;
    harness.currentContent.value = draft.content;
    harness.currentUpdatedAt.value = draft.updatedAt;
    harness.dirty.value = true;
    return harness;
  }

  test("a retried autosave keeps the edit time and replaces the losing draft with the winner", async () => {
    const harness = activeDraft();
    const stamps: (string | null)[] = [];
    harness.setApiHandler(async (_input, init) => {
      stamps.push(new Headers(init?.headers).get("X-Kladde-Edited-At"));
      if (stamps.length === 1) throw new Error("network lost");
      return jsonResponse(winner);
    });

    await expect(harness.controller.saveCurrent()).rejects.toThrow("network lost");
    await harness.controller.saveCurrent();
    await harness.controller.saveCurrent();

    expect(stamps).toEqual([UPDATED_AT, UPDATED_AT]);
    expect(harness.cache.get("list")).toMatchObject(winner);
    expect(harness.currentContent.value).toBe(winner.content);
    expect(harness.currentUpdatedAt.value).toBe(winner.updatedAt);
    expect(harness.dirty.value).toBe(false);
  });

  test("preserves a later edit and its time while an older response arrives", async () => {
    const harness = activeDraft();
    const latest = { ...draft, updatedAt: "2026-07-17T10:01:00.002Z" };
    const stamps: (string | null)[] = [];
    harness.setApiHandler(async (_input, init) => {
      stamps.push(new Headers(init?.headers).get("X-Kladde-Edited-At"));
      if (stamps.length > 1) return jsonResponse(latest);
      harness.cache.set("list", latest);
      harness.currentUpdatedAt.value = latest.updatedAt;
      return jsonResponse(winner);
    });

    await harness.controller.saveCurrent();
    expect(harness.cache.get("list")).toMatchObject(latest);
    expect(harness.dirty.value).toBe(true);
    await harness.controller.saveCurrent();
    expect(stamps).toEqual([UPDATED_AT, latest.updatedAt]);
    expect(harness.dirty.value).toBe(false);
  });

  test.each(["save", "create", "rename"])(
    "a tombstone beats an offline %s without recreating the note",
    async (operation) => {
      const rename = {
        type: "rename",
        oldKey: "old",
        newKey: "list",
        editedAt: UPDATED_AT,
      } as const;
      const harness = activeDraft(operation === "rename" ? [rename] : []);
      if (operation === "create") harness.cache.set("list", { ...draft, existsOnServer: false });
      let calls = 0;
      harness.setApiHandler(async (_input, init) => {
        if (!init?.method) return jsonResponse([]);
        calls++;
        return new Response(null, { status: 204 });
      });

      await harness.controller.syncWithServer();
      expect(harness.failures).toEqual([]);
      expect(harness.cache.size).toBe(0);
      expect(harness.pendingOps.value).toEqual([]);
      expect(harness.selectedKey.value).toBe("");
      expect(harness.dirty.value).toBe(false);
      expect(calls).toBe(1);
    },
  );

  test("unfinished deletes and renames without an edit clock defer to the server", async () => {
    const harness = makeHarness(
      [{ ...draft, dirty: false }],
      [
        { type: "delete", key: "deleted", editedAt: "" },
        { type: "rename", oldKey: "original", newKey: "list", editedAt: "" },
      ],
    );
    const remote = ["deleted", "original"].map((key) => ({ ...winner, key, title: key }));
    harness.setApiHandler(async (input, init) => {
      if (init?.method) throw new Error("unexpected write");
      const url = requestUrl(input);
      return jsonResponse(
        url === "/client-api/notes" ? remote : remote.find((n) => url.endsWith(n.key)),
      );
    });
    await harness.controller.syncWithServer();

    expect(harness.failures).toEqual([]);
    expect(harness.pendingOps.value).toEqual([]);
    expect([...harness.cache.keys()]).toEqual(["deleted", "original"]);
  });

  test("an older offline delete is retired and the newer note is fetched", async () => {
    const harness = makeHarness([], [{ type: "delete", key: draft.key, editedAt: UPDATED_AT }]);
    harness.setApiHandler(async (input, init) => {
      if (init?.method === "DELETE") {
        expect(new Headers(init.headers).get("X-Kladde-Edited-At")).toBe(UPDATED_AT);
        return new Response(null, { status: 204 });
      }
      return jsonResponse(requestUrl(input) === "/client-api/notes" ? [winner] : winner);
    });
    await harness.controller.syncWithServer();

    expect(harness.failures).toEqual([]);
    expect(harness.pendingOps.value).toEqual([]);
    expect(harness.cache.get("list")).toMatchObject(winner);
  });

  test("a dirty rename sends the latest snapshot once and restores the original when it loses", async () => {
    const harness = activeDraft([
      { type: "rename", oldKey: "old", newKey: "list", editedAt: "2026-07-17T09:00:00.000Z" },
    ]);
    const original = { ...winner, title: "old", key: "old" };
    const writes: string[] = [];
    harness.setApiHandler(async (input, init) => {
      if (!init?.method) return jsonResponse([original]);
      writes.push(requestUrl(input));
      expect(new Headers(init.headers).get("X-Kladde-Edited-At")).toBe(UPDATED_AT);
      expect(JSON.parse(init.body as string)).toEqual({
        newTitle: draft.title,
        newCollection: "",
        content: draft.content,
      });
      return jsonResponse(original);
    });

    await harness.controller.saveCurrent();
    await harness.controller.syncWithServer();
    expect(harness.failures).toEqual([]);
    expect(writes).toEqual(["/client-api/notes/old/rename"]);
    expect(harness.pendingOps.value).toEqual([]);
    expect(harness.cache.has("list")).toBe(false);
    expect(harness.cache.get("old")).toMatchObject(original);
    expect(harness.selectedKey.value).toBe("old");
    expect(harness.currentContent.value).toBe(original.content);
    expect(harness.dirty.value).toBe(false);
  });

  test("reports non-404 note pull failures instead of claiming a successful sync", async () => {
    const harness = makeHarness();
    harness.setApiHandler(async (input) => {
      if (requestUrl(input) === "/client-api/notes") {
        return jsonResponse([
          {
            key: "remote",
            title: "remote",
            collection: "",
            updatedAt: UPDATED_AT,
            starred: false,
          },
        ]);
      }
      throw new Error("network failed");
    });

    await harness.controller.syncWithServer();

    expect(harness.failures).toHaveLength(1);
    expect(harness.cache.has("remote")).toBe(false);
  });

  test("does not overwrite an edit made while a remote note is being fetched", async () => {
    const local: CachedNote = {
      key: "remote",
      title: "remote",
      collection: "",
      content: "old",
      updatedAt: "2026-07-17T09:00:00.000Z",
      dirty: false,
      existsOnServer: true,
    };
    const harness = makeHarness([local]);
    harness.setApiHandler(async (input) => {
      if (requestUrl(input) === "/client-api/notes") {
        return jsonResponse([{ ...local, updatedAt: UPDATED_AT }]);
      }

      harness.cache.set("remote", {
        ...local,
        content: "local edit",
        updatedAt: "2026-07-17T10:01:00.000Z",
        dirty: true,
      });
      return jsonResponse({ ...local, content: "server edit", updatedAt: UPDATED_AT });
    });

    await harness.controller.syncWithServer();

    expect(harness.cache.get("remote")?.content).toBe("local edit");
    expect(harness.cache.get("remote")?.dirty).toBe(true);
  });

  test("continues a rename chain when the note is renamed again in flight", async () => {
    const target: CachedNote = {
      key: "b",
      title: "b",
      collection: "",
      content: "content",
      updatedAt: UPDATED_AT,
      dirty: false,
      existsOnServer: true,
    };
    const harness = makeHarness(
      [target],
      [{ type: "rename", oldKey: "a", newKey: "b", editedAt: UPDATED_AT }],
    );
    const renameRequests: string[] = [];

    harness.setApiHandler(async (input) => {
      const url = requestUrl(input);
      if (url.endsWith("/a/rename")) {
        renameRequests.push(url);
        harness.cache.delete("b");
        harness.cache.set("c", { ...target, key: "c", title: "c" });
        harness.pendingOps.value = [
          { type: "rename", oldKey: "a", newKey: "c", editedAt: UPDATED_AT },
        ];
        return jsonResponse({ ...target, key: "b", title: "b" });
      }
      if (url.endsWith("/b/rename")) {
        renameRequests.push(url);
        return jsonResponse({ ...target, key: "c", title: "c" });
      }
      if (url === "/client-api/notes") {
        return jsonResponse([{ ...target, key: "c", title: "c" }]);
      }
      throw new Error(`unexpected request: ${url}`);
    });

    await harness.controller.syncWithServer();

    expect(renameRequests).toEqual(["/client-api/notes/a/rename", "/client-api/notes/b/rename"]);
    expect(harness.pendingOps.value).toEqual([]);
    expect(harness.cache.has("b")).toBe(false);
    expect(harness.cache.get("c")?.existsOnServer).toBe(true);
  });

  test("deletes the server's renamed note when a delete supersedes an in-flight rename", async () => {
    const target: CachedNote = {
      key: "b",
      title: "b",
      collection: "",
      content: "content",
      updatedAt: UPDATED_AT,
      dirty: false,
      existsOnServer: true,
    };
    const harness = makeHarness(
      [target],
      [{ type: "rename", oldKey: "a", newKey: "b", editedAt: UPDATED_AT }],
    );
    const deletes: string[] = [];

    harness.setApiHandler(async (input, init) => {
      const url = requestUrl(input);
      if (url === "/client-api/notes/a/rename") {
        await harness.controller.mutatePendingOps(
          () => [{ type: "delete", key: "a", editedAt: UPDATED_AT }],
          "b",
        );
        return jsonResponse({ ...target, key: "b 2", title: "b 2" });
      }
      if (init?.method === "DELETE") {
        deletes.push(url);
        return jsonResponse({});
      }
      if (url === "/client-api/notes") return jsonResponse([]);
      throw new Error(`unexpected request: ${url}`);
    });

    await harness.controller.syncWithServer();

    expect(deletes).toEqual(["/client-api/notes/b%202"]);
    expect(harness.pendingOps.value).toEqual([]);
    expect(harness.cache.size).toBe(0);
  });

  test("marks a missing rename target dirty so it can be created", async () => {
    const target: CachedNote = {
      key: "new",
      title: "new",
      collection: "",
      content: "content",
      updatedAt: UPDATED_AT,
      dirty: false,
      existsOnServer: true,
    };
    const harness = makeHarness(
      [target],
      [{ type: "rename", oldKey: "old", newKey: "new", editedAt: UPDATED_AT }],
    );
    let renameFailed = false;
    harness.setApiHandler(async (input, init) => {
      const url = requestUrl(input);
      if (url.endsWith("/rename")) {
        renameFailed = true;
        throw new ApiError(404, "not found");
      }
      if (url === "/client-api/notes" && init?.method === "POST") {
        return jsonResponse({ ...target, updatedAt: UPDATED_AT }, 201);
      }
      if (url === "/client-api/notes") return jsonResponse([{ ...target }]);
      throw new Error(`unexpected request: ${url}`);
    });

    await harness.controller.syncWithServer();

    expect(renameFailed).toBe(true);
    expect(harness.pendingOps.value).toEqual([]);
    expect(harness.cache.get("new")?.existsOnServer).toBe(true);
    expect(harness.cache.get("new")?.dirty).toBe(false);
  });
});
