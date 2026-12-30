// @vitest-environment node

import { describe, expectTypeOf, test } from "vitest";
import type { EvenerDiagnostics, EvenerSkillDiagnostic, EvenerSkillInfo, ThreadCapabilities } from "./types.gen";

// These generated capability and catalog types define which skill choices the
// composer may offer and which diagnostics it can render.

describe("generated skill input contract types", () => {
  test("ThreadCapabilities.skillInput is an optional boolean", () => {
    expectTypeOf<ThreadCapabilities>().toHaveProperty("skillInput").toEqualTypeOf<boolean | undefined>();
  });

  test("EvenerSkillInfo carries the invocation controls without omission", () => {
    expectTypeOf<EvenerSkillInfo>().toHaveProperty("disableModelInvocation").toEqualTypeOf<boolean>();
    expectTypeOf<EvenerSkillInfo>().toHaveProperty("userInvocable").toEqualTypeOf<boolean>();
    expectTypeOf<EvenerSkillInfo>().toHaveProperty("available").toEqualTypeOf<boolean>();
    expectTypeOf<EvenerSkillInfo>().toHaveProperty("allowedTools").toEqualTypeOf<string[] | undefined>();
  });

  test("EvenerSkillDiagnostic carries the discovery detail fields", () => {
    expectTypeOf<EvenerSkillDiagnostic>().toHaveProperty("category").toEqualTypeOf<string>();
    expectTypeOf<EvenerSkillDiagnostic>().toHaveProperty("name").toEqualTypeOf<string | undefined>();
    expectTypeOf<EvenerSkillDiagnostic>().toHaveProperty("source").toEqualTypeOf<string>();
    expectTypeOf<EvenerSkillDiagnostic>().toHaveProperty("otherSource").toEqualTypeOf<string | undefined>();
    expectTypeOf<EvenerSkillDiagnostic>().toHaveProperty("field").toEqualTypeOf<string | undefined>();
    expectTypeOf<EvenerSkillDiagnostic>().toHaveProperty("message").toEqualTypeOf<string>();
    expectTypeOf<EvenerDiagnostics>()
      .toHaveProperty("skillDiagnostics")
      .toEqualTypeOf<EvenerSkillDiagnostic[] | undefined>();
  });
});
