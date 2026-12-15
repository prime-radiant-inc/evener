import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { useProtectedImage } from "./authImage";

function Probe({ src }: { src: string }) {
  const resolved = useProtectedImage(src);
  return <span data-testid="resolved">{resolved ?? "pending"}</span>;
}

afterEach(() => {
  cleanup();
  window.localStorage.clear();
  vi.unstubAllGlobals();
});

test("revokes the object URL when the image unmounts", async () => {
  window.localStorage.setItem("evener_hub_auth_token", "secret");
  const revoke = vi.fn();
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("image", { status: 200 })));
  vi.stubGlobal(
    "URL",
    class extends URL {
      static createObjectURL = () => "blob:image";
      static revokeObjectURL = revoke;
    },
  );
  const view = render(<Probe src="/s/ref/images/aaa" />);
  await waitFor(() => expect(screen.getByTestId("resolved").textContent).toBe("blob:image"));
  view.unmount();
  expect(revoke).toHaveBeenCalledWith("blob:image");
});

test("never shows the previous image while a new protected source loads", async () => {
  window.localStorage.setItem("evener_hub_auth_token", "secret");
  let nextBlob = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn().mockImplementation(() => Promise.resolve(new Response("image", { status: 200 }))),
  );
  vi.stubGlobal(
    "URL",
    class extends URL {
      static createObjectURL = () => `blob:image-${++nextBlob}`;
      static revokeObjectURL = () => {};
    },
  );
  const view = render(<Probe src="/s/ref/images/a" />);
  await waitFor(() => expect(screen.getByTestId("resolved").textContent).toBe("blob:image-1"));
  view.rerender(<Probe src="/s/ref/images/b" />);
  expect(screen.getByTestId("resolved").textContent).toBe("pending");
  await waitFor(() => expect(screen.getByTestId("resolved").textContent).toBe("blob:image-2"));
});

test("revokes the previous object URL when the source changes", async () => {
  window.localStorage.setItem("evener_hub_auth_token", "secret");
  let nextBlob = 0;
  const revoke = vi.fn();
  vi.stubGlobal(
    "fetch",
    vi.fn().mockImplementation(() => Promise.resolve(new Response("image", { status: 200 }))),
  );
  vi.stubGlobal(
    "URL",
    class extends URL {
      static createObjectURL = () => `blob:image-${++nextBlob}`;
      static revokeObjectURL = revoke;
    },
  );
  const view = render(<Probe src="/s/ref/images/a" />);
  await waitFor(() => expect(screen.getByTestId("resolved").textContent).toBe("blob:image-1"));
  view.rerender(<Probe src="/s/ref/images/b" />);
  await waitFor(() => expect(screen.getByTestId("resolved").textContent).toBe("blob:image-2"));
  expect(revoke).toHaveBeenCalledWith("blob:image-1");
  view.unmount();
  expect(revoke).toHaveBeenCalledWith("blob:image-2");
});
