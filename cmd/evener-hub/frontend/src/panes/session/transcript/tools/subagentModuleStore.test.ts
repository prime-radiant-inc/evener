import { cleanup } from "@testing-library/react";
import { afterEach } from "vitest";
import { resetSubagentModuleStoreForTests } from "./subagentModuleStore";

afterEach(() => {
  cleanup();
  resetSubagentModuleStoreForTests();
});
