import { expect, it } from "vitest";
import { approvalPreview } from "./ApprovalPreview";

it("identifies a write by its filename even in a narrow rail", () => {
  const request = { approval_tool: "write_file", approval_target: "/workspace/projects/123456789/ledger/feed_key.py" };
  expect(approvalPreview(request)).toBe("Write …/ledger/feed_key.py?");
  expect(approvalPreview(request, true)).toBe("Write …/feed_key.py?");
});
it("leaves opaque permissions to the supplied title", () => {
  expect(approvalPreview({})).toBeUndefined();
});
