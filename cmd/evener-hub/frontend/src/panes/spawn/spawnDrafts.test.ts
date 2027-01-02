// Draft-owned provenance for onboarding: an explicit model choice bumps a
// revision even when the value does not change, so automatic discovery can
// tell "the person chose this" from "we filled it in" without comparing model
// strings. The connection scope is also draft-owned, so it survives a remount
// and stays with its own draft rather than leaking to another scope.

import { afterEach, beforeEach, describe, expect, test } from "vitest";
import { computeTextDigest } from "../../stores/attachmentHydration";
import { stagedImageRangesAddedBy } from "../session/composer/skillDocument";
import { defaultsKeyFor, GLOBAL_MODEL_KEY, GLOBAL_WORKING_DIR_KEY } from "./spawnDefaults";
import {
  applySpawnURL,
  markModelChoice,
  reseedSpawnDirectory,
  resetSpawnDraftsForTests,
  selectSpawnDirectory,
  setDraftField,
  spawnDraftsStore,
  spawnMessageKey,
  startFormKey,
  updateSpawnPrompt,
} from "./spawnDrafts";

beforeEach(() => {
  localStorage.clear();
  resetSpawnDraftsForTests();
});

afterEach(() => {
  localStorage.clear();
  resetSpawnDraftsForTests();
});

describe("spawnMessageKey", () => {
  test("ignores the redundant skill offset a file mention emits", () => {
    const plain = {
      prompt: "/same @src/app.go",
      skillNames: ["same"],
      commandNames: [],
      mentions: undefined,
    };
    const completed = {
      ...plain,
      mentions: [
        { kind: "skill" as const, name: "same", offset: 0 },
        { kind: "file" as const, name: "src/app.go", offset: 6 },
      ],
    };
    expect(spawnMessageKey(completed, [])).toBe(spawnMessageKey(plain, []));
  });
});

describe("startFormKey", () => {
  test("keeps an existing Global form's digest while a Project scope extends it", () => {
    const form = {
      prompt: "hello",
      skillNames: [],
      commandNames: [],
      harness: "",
      harnessOptionChoices: null,
      model: "",
      sessionInstances: null,
      reasoningEffort: "",
      accessMode: "",
      source: "local",
      manager: true,
      projectManager: false,
      advancedOverrides: {},
      advancedValues: {},
      pluginSelection: { mode: "default" as const },
    };
    const legacy = computeTextDigest(
      JSON.stringify([
        "/tmp/form",
        "local",
        "hello",
        [],
        [],
        [],
        [],
        "",
        null,
        "",
        null,
        "",
        "",
        true,
        [],
        [],
        form.pluginSelection,
      ]),
    );
    expect(startFormKey("/tmp/form", form, [])).toBe(legacy);
    expect(startFormKey("/tmp/form", { ...form, projectManager: true }, [])).not.toBe(legacy);
  });
});

describe("modelChoiceRevision", () => {
  test("starts at 0 when the draft has no saved model", () => {
    const draft = selectSpawnDirectory("/tmp/no-saved-model");
    expect(draft.fields.getState().model).toBe("");
    expect(draft.fields.getState().modelChoiceRevision).toBe(0);
  });

  test("starts at 1 for a nonempty saved model", () => {
    localStorage.setItem(GLOBAL_WORKING_DIR_KEY, "/tmp/saved-model");
    localStorage.setItem(GLOBAL_MODEL_KEY, "openai/gpt-5");

    const draft = selectSpawnDirectory("/tmp/saved-model");
    expect(draft.fields.getState().model).toBe("openai/gpt-5");
    expect(draft.fields.getState().modelChoiceRevision).toBe(1);
  });

  test("increments for every explicit choice, including an unchanged empty model", () => {
    const draft = selectSpawnDirectory("/tmp/explicit-empty");
    expect(draft.fields.getState().model).toBe("");
    expect(draft.fields.getState().modelChoiceRevision).toBe(0);

    markModelChoice(draft);
    markModelChoice(draft);

    // The value is still empty: a revision, not a string comparison, is what
    // records that the person explicitly chose the empty/default value twice.
    expect(draft.fields.getState().model).toBe("");
    expect(draft.fields.getState().modelChoiceRevision).toBe(2);
  });

  test("is not the same-value no-op setDraftField performs", () => {
    const draft = selectSpawnDirectory("/tmp/same-value");
    setDraftField(draft, "model", "team-local/chosen");
    expect(draft.fields.getState().modelChoiceRevision).toBe(0);

    // Setting the identical value is deliberately a no-op in the draft owner,
    // so provenance has to be recorded through markModelChoice at the entry
    // point instead.
    setDraftField(draft, "model", "team-local/chosen");
    expect(draft.fields.getState().modelChoiceRevision).toBe(0);

    markModelChoice(draft);
    expect(draft.fields.getState().model).toBe("team-local/chosen");
    expect(draft.fields.getState().modelChoiceRevision).toBe(1);
  });

  test("survives leaving and re-selecting the same draft", () => {
    const draft = selectSpawnDirectory("/tmp/revision-a");
    markModelChoice(draft);
    selectSpawnDirectory("/tmp/revision-b");
    const returned = selectSpawnDirectory("/tmp/revision-a");

    expect(returned).toBe(draft);
    expect(returned.fields.getState().modelChoiceRevision).toBe(1);
  });
});

describe("providerConnectionScope", () => {
  test("starts null and is not persisted", () => {
    const draft = selectSpawnDirectory("/tmp/scope-none");
    expect(draft.fields.getState().providerConnectionScope).toBeNull();
    expect(localStorage.length).toBe(0);
  });

  test("belongs to one draft and survives leaving and returning to it", () => {
    const first = selectSpawnDirectory("/tmp/scope-a");
    const scope = { source: "local", harness: "evener", cwd: "/tmp/scope-a" };
    setDraftField(first, "providerConnectionScope", scope);
    markModelChoice(first);

    const second = selectSpawnDirectory("/tmp/scope-b");
    expect(second.fields.getState().providerConnectionScope).toBeNull();
    expect(second.fields.getState().modelChoiceRevision).toBe(0);

    const returned = selectSpawnDirectory("/tmp/scope-a");
    expect(returned).toBe(first);
    expect(returned.fields.getState().providerConnectionScope).toEqual(scope);
    expect(localStorage.length).toBe(0);
  });

  test("is separate from the saved per-project defaults blob", () => {
    localStorage.setItem(defaultsKeyFor("/tmp/scope-saved"), JSON.stringify({ model: "openai/gpt-5" }));
    const draft = selectSpawnDirectory("/tmp/scope-saved");
    setDraftField(draft, "providerConnectionScope", {
      source: "local",
      harness: "external",
      cwd: "/tmp/scope-saved",
    });

    // The in-memory scope is not an onboarding-completed flag and never rides
    // the sticky defaults a later mount reads.
    expect(JSON.parse(localStorage.getItem(defaultsKeyFor("/tmp/scope-saved")) ?? "null")).toEqual({
      model: "openai/gpt-5",
    });
  });

  test("a reseeded draft keeps its choice revision and replaces the scope it stores", () => {
    const draft = selectSpawnDirectory("/tmp/scope-reseed");
    setDraftField(draft, "providerConnectionScope", {
      source: "local",
      harness: "evener",
      cwd: "/tmp/scope-reseed",
    });
    markModelChoice(draft);
    reseedSpawnDirectory(draft, "/tmp/scope-reseed-moved");

    const current = spawnDraftsStore.getState().current;
    expect(current?.fields.getState().modelChoiceRevision).toBe(1);
    expect(current?.fields.getState().providerConnectionScope?.cwd).toBe("/tmp/scope-reseed");
  });
});

test("a draft displaced by a host reseed stops autosaving", () => {
  const displaced = selectSpawnDirectory("/tmp/reseed-displaced");
  setDraftField(displaced, "prompt", "displaced prompt");
  const live = selectSpawnDirectory("/tmp/reseed-live");
  setDraftField(live, "prompt", "live prompt");
  reseedSpawnDirectory(live, "/tmp/reseed-displaced");

  setDraftField(displaced, "model", "changed-after-disposal");
  const stored = Array.from({ length: localStorage.length }, (_, index) =>
    localStorage.getItem(localStorage.key(index) ?? ""),
  );
  expect(stored.some((value) => value?.includes("changed-after-disposal"))).toBe(false);
});

describe("staged image marker ranges", () => {
  test("an attachment splice stages the occurrence it inserted, and a strip retires it", () => {
    const draft = selectSpawnDirectory("/tmp/staged-ranges");
    setDraftField(draft, "prompt", "see ");

    // The attachment pipeline's one write for a staged pick: the splice names
    // the exact span the staging inserted, so only that occurrence is staged.
    const insertion = { start: 4, end: 4, insertedLength: 9 };
    updateSpawnPrompt(
      draft,
      "see [image 1]",
      undefined,
      insertion,
      stagedImageRangesAddedBy("see [image 1]", insertion),
    );
    expect(draft.fields.getState().stagedImageRanges).toEqual([{ marker: 1, start: 4, end: 13 }]);

    // Removing the marker's own text through its strip splice retires the
    // record, so a later identical literal the person types is prose, never a
    // staged reference.
    updateSpawnPrompt(draft, "see ", undefined, { start: 4, end: 13, insertedLength: 0 });
    expect(draft.fields.getState().stagedImageRanges).toEqual([]);
  });

  test("an editor value keeps the ranges it serialized and clears them when none remain", () => {
    const draft = selectSpawnDirectory("/tmp/staged-value");

    updateSpawnPrompt(draft, {
      text: "hi [image 3]",
      skillNames: [],
      stagedImageRanges: [{ marker: 3, start: 3, end: 12 }],
    });
    expect(draft.fields.getState().stagedImageRanges).toEqual([{ marker: 3, start: 3, end: 12 }]);

    updateSpawnPrompt(draft, { text: "hi", skillNames: [] });
    expect(draft.fields.getState().stagedImageRanges).toEqual([]);
  });

  test("a prompt prefill retires the staged record of the prompt it replaces", () => {
    window.history.pushState({}, "", "/new?dir=/tmp/prefill-staged");
    applySpawnURL();
    const draft = selectSpawnDirectory("/tmp/prefill-staged");
    const insertion = { start: 0, end: 0, insertedLength: 9 };
    updateSpawnPrompt(draft, "[image 1] go", undefined, insertion, stagedImageRangesAddedBy("[image 1] go", insertion));
    expect(draft.fields.getState().stagedImageRanges).toEqual([{ marker: 1, start: 0, end: 9 }]);

    window.history.pushState({}, "", "/new?dir=/tmp/prefill-staged&prompt=%5Bimage%201%5D%20fresh");
    applySpawnURL();
    expect(draft.fields.getState().prompt).toBe("[image 1] fresh");
    // The prefill is fresh prose: nothing in it was staged by this composer,
    // so its literal must not inherit the replaced prompt's pill.
    expect(draft.fields.getState().stagedImageRanges).toEqual([]);
  });
});
