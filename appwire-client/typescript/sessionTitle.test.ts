import { expect, test } from "vitest";
import { sessionTitle } from "./sessionTitle";

const standIn = "session a1B2c3";

test("the best source that names the session wins", () => {
  expect(sessionTitle("given", "navigation")).toBe("given");
  expect(sessionTitle(undefined, "navigation")).toBe("navigation");
  expect(sessionTitle("", " ", "navigation")).toBe("navigation");
});

test("a stand-in gives way to a title of any other source", () => {
  expect(sessionTitle(standIn, "navigation")).toBe("navigation");
  expect(sessionTitle(standIn, "", undefined, "opened as")).toBe("opened as");
  expect(sessionTitle("given", standIn)).toBe("given");
});

test("a stand-in is shown while no source knows better", () => {
  expect(sessionTitle(standIn)).toBe(standIn);
  expect(sessionTitle("", standIn)).toBe(standIn);
  expect(sessionTitle(standIn, "session Z9y8X7")).toBe(standIn);
});

test("nothing named is no title", () => {
  expect(sessionTitle(undefined, "", " ")).toBeUndefined();
});
