import { act, cleanup, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { iPhoneHost } from "../../../shell/iPhoneHost";
import { prefsStore, resetPrefsStoreForTests } from "../../../stores/prefs";
import { resetToastStoreForTests } from "../../../widgets/toast/store";
import { toastKinds } from "../../../widgets/toast/toastTestUtils";
import { NotificationsSection } from "./notifications";
import { renderWithToasts } from "./settingsTestUtils";

vi.mock("../../../shell/iPhoneHost", async (importOriginal) => {
  const original = await importOriginal<typeof import("../../../shell/iPhoneHost")>();
  return {
    ...original,
    iPhoneHost: vi.fn(() => undefined),
    tellIPhoneHost: vi.fn(),
  };
});

// jsdom does not implement the Notification API at all - a minimal
// controllable stand-in, scoped to this file. A plain object (not a class - Biome's own
// noStaticOnlyClass rejects a static-members-only class) with the same two
// members tests drive directly: real Notification.permission is a static
// getter, requestPermission() a static method.
const FakeNotification = {
  permission: "default" as NotificationPermission,
  requestPermission: vi.fn<() => Promise<NotificationPermission>>(),
};

beforeEach(() => {
  localStorage.clear();
  resetPrefsStoreForTests();
  resetToastStoreForTests();
  FakeNotification.permission = "default";
  FakeNotification.requestPermission = vi.fn<() => Promise<NotificationPermission>>();
  // @ts-expect-error test stand-in, see FakeNotification's own comment
  globalThis.Notification = FakeNotification;
});

afterEach(() => {
  cleanup();
  // @ts-expect-error undo the stand-in so other test files see no Notification global (matches jsdom's own default)
  delete globalThis.Notification;
});

test.each([
  [false, false],
  [true, false],
  [false, true],
  [true, true],
])("notification scope is available only for enabled channels, sound=%s desktop=%s", (sound, os) => {
  FakeNotification.permission = "granted";
  prefsStore.getState().setNotification("sound", sound);
  prefsStore.getState().setNotification("os", os);
  renderWithToasts(<NotificationsSection />);
  expect(screen.queryAllByRole("radio").length > 0).toBe(sound || os);
});

test.each(["default", "denied"] as const)(
  "a saved but unavailable desktop channel hides alert scope (%s)",
  (permission) => {
    FakeNotification.permission = permission;
    prefsStore.getState().setNotification("os", true);
    renderWithToasts(<NotificationsSection />);
    expect(screen.queryByRole("radiogroup")).toBeNull();
  },
);

test("hiding and restoring sound options preserves the chosen notification scope", async () => {
  prefsStore.getState().setNotification("sound", true);
  renderWithToasts(<NotificationsSection />);
  const user = userEvent.setup();
  await user.click(screen.getByRole("radio", { name: "Everything needing me" }));
  await user.click(screen.getByRole("switch", { name: "Sound" }));
  expect(screen.queryAllByRole("radio")).toEqual([]);
  expect(prefsStore.getState().notificationsLoudScope).toBe("all");
  await user.click(screen.getByRole("switch", { name: "Sound" }));
  expect(screen.getByRole("radio", { name: "Everything needing me" }).getAttribute("aria-checked")).toBe("true");
});

describe("native iPhone alert preferences", () => {
  const preferences = { failures: false, questions: true, hold: false, haptics: true };
  let postMessage: ReturnType<typeof vi.fn<(json: string) => void>>;

  beforeEach(() => {
    postMessage = vi.fn<(json: string) => void>();
    vi.mocked(iPhoneHost).mockReturnValue({ postMessage });
  });

  test("reads the saved device choices and sends changes to the native owner", async () => {
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);

    expect(JSON.parse(postMessage.mock.calls[0]?.[0] ?? "null")).toEqual({ type: "getAlertPreferences" });
    expect(screen.queryByRole("switch", { name: "A session fails" })).toBeNull();

    await act(async () => {
      window.dispatchEvent(
        new MessageEvent("message", {
          data: JSON.stringify({ type: "alertPreferences", preferences }),
          origin: "",
          source: null,
        }),
      );
    });

    const failureSwitch = screen.getByRole("switch", { name: "A session fails" });
    expect(screen.getByRole("region", { name: "In-app alerts on this iPhone" }).contains(failureSwitch)).toBe(true);
    expect(
      screen.getByRole("region", { name: "In this browser" }).contains(screen.getByRole("switch", { name: "Sound" })),
    ).toBe(true);
    expect(screen.queryByText("Saved in this browser.")).toBeNull();
    expect(failureSwitch.getAttribute("aria-checked")).toBe("false");
    expect(
      screen
        .getByRole("switch", { name: "A session asks a question, needs approval, or needs your reply" })
        .getAttribute("aria-checked"),
    ).toBe("true");
    expect(
      screen.getByRole("switch", { name: "Hold alerts while reading or typing" }).getAttribute("aria-checked"),
    ).toBe("false");
    expect(screen.getByRole("switch", { name: "Haptics" }).getAttribute("aria-checked")).toBe("true");
    await user.click(failureSwitch);
    expect(JSON.parse(postMessage.mock.lastCall?.[0] ?? "null")).toEqual({
      type: "setAlertPreference",
      key: "failures",
      value: true,
    });

    await act(async () => {
      window.dispatchEvent(
        new MessageEvent("message", {
          data: JSON.stringify({ type: "alertPreferences", preferences: { ...preferences, failures: true } }),
          origin: "",
          source: null,
        }),
      );
    });
    expect(failureSwitch.getAttribute("aria-checked")).toBe("true");
  });

  test("does not show or request native alert preferences in a browser", () => {
    vi.mocked(iPhoneHost).mockReturnValue(undefined);
    renderWithToasts(<NotificationsSection />);

    expect(postMessage).not.toHaveBeenCalled();
    expect(screen.queryByRole("switch", { name: "A session fails" })).toBeNull();
    expect(screen.getByRole("switch", { name: "Title bar count" })).toBeTruthy();
  });
});

test("title bar count defaults checked; favicon/OS/sound default unchecked; Alert for defaults to Questions, reply requests, approvals & errors", () => {
  renderWithToasts(<NotificationsSection />);
  expect(screen.getByRole("switch", { name: "Title bar count" }).getAttribute("aria-checked")).toBe("true");
  expect(screen.getByRole("switch", { name: "Browser tab indicator" }).getAttribute("aria-checked")).toBe("false");
  expect(screen.getByRole("switch", { name: "Desktop notifications" }).getAttribute("aria-checked")).toBe("false");
  expect(screen.getByRole("switch", { name: "Sound" }).getAttribute("aria-checked")).toBe("false");
  expect(screen.queryAllByRole("radio")).toEqual([]);
  expect(prefsStore.getState().notificationsLoudScope).toBe("asks");
});

describe("Title bar count / Browser tab indicator / Sound - plain toggles, no permission gate", () => {
  // Title bar count now defaults ON, so the first click turns it OFF - the
  // opposite direction of every other toggle in this file, but the same
  // persistence behavior.
  test("Title bar count persists independently without a toast", async () => {
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);

    await user.click(screen.getByRole("switch", { name: "Title bar count" }));

    expect(prefsStore.getState().notifications).toEqual({ title: false, favicon: false, os: false, sound: false });
    expect(toastKinds()).toEqual([]);
  });

  test("Sound persists independently", async () => {
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);

    await user.click(screen.getByRole("switch", { name: "Sound" }));

    expect(prefsStore.getState().notifications.sound).toBe(true);
    // title stays at its shipped default (on) - untouched by this toggle.
    expect(prefsStore.getState().notifications.title).toBe(true);
  });
});

describe("Desktop notifications - permission-gated toggle", () => {
  test("browser permission changes update both the switch and alert scope without reload", async () => {
    const status = new EventTarget();
    const query = vi.fn().mockResolvedValue(status);
    Object.defineProperty(navigator, "permissions", { configurable: true, value: { query } });
    try {
      prefsStore.getState().setNotification("os", true);
      FakeNotification.permission = "granted";
      await act(async () => {
        renderWithToasts(<NotificationsSection />);
      });
      expect(query).toHaveBeenCalledWith({ name: "notifications" });
      const desktop = screen.getByRole("switch", { name: "Desktop notifications" });
      expect(desktop.getAttribute("aria-checked")).toBe("true");
      FakeNotification.permission = "denied";
      act(() => {
        status.dispatchEvent(new Event("change"));
      });
      expect(desktop.getAttribute("aria-checked")).toBe("false");
      expect(desktop.hasAttribute("disabled")).toBe(true);
      expect(screen.queryAllByRole("radio")).toEqual([]);
      expect(screen.getByTestId("notification-availability").textContent).toContain("resume");
      expect(prefsStore.getState().notifications.os).toBe(true);
      FakeNotification.permission = "granted";
      act(() => {
        status.dispatchEvent(new Event("change"));
      });
      expect(desktop.getAttribute("aria-checked")).toBe("true");
      expect(screen.queryByTestId("notification-availability")).toBeNull();
      expect(screen.getAllByRole("radio")).toHaveLength(2);
    } finally {
      Reflect.deleteProperty(navigator, "permissions");
    }
  });

  test("a saved choice can be cancelled while blocked, with a focus fallback for browser changes", async () => {
    prefsStore.getState().setNotification("os", true);
    FakeNotification.permission = "denied";
    renderWithToasts(<NotificationsSection />);
    await userEvent.setup().click(screen.getByRole("button", { name: "Keep off" }));
    expect(prefsStore.getState().notifications.os).toBe(false);
    FakeNotification.permission = "granted";
    act(() => {
      window.dispatchEvent(new Event("focus"));
    });
    expect(screen.queryByTestId("notification-availability")).toBeNull();
    const desktop = screen.getByRole("switch", { name: "Desktop notifications" });
    expect(desktop.hasAttribute("disabled")).toBe(false);
    expect(desktop.getAttribute("aria-checked")).toBe("false");
    expect(FakeNotification.requestPermission).not.toHaveBeenCalled();
  });

  test("a pending permission decision prevents duplicate requests without blocking other preferences", async () => {
    let resolve!: (value: NotificationPermission) => void;
    const decision = new Promise<NotificationPermission>((resolvePromise) => {
      resolve = resolvePromise;
    });
    FakeNotification.requestPermission.mockReturnValue(decision);
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);
    const desktop = screen.getByRole("switch", { name: "Desktop notifications" });
    await user.click(desktop);
    expect(desktop.getAttribute("aria-disabled")).toBe("true");
    expect(document.activeElement).toBe(desktop);
    expect(screen.getByTestId("notification-availability").getAttribute("role")).toBe("status");
    await user.click(desktop);
    await user.click(screen.getByRole("switch", { name: "Sound" }));
    expect(prefsStore.getState().notifications.sound).toBe(true);
    expect(FakeNotification.requestPermission).toHaveBeenCalledTimes(1);
    await act(async () => {
      FakeNotification.permission = "granted";
      resolve("granted");
      await decision;
    });
    expect(desktop.hasAttribute("aria-disabled")).toBe(false);
    expect(prefsStore.getState().notifications.os).toBe(true);
  });

  test("dismissing the browser prompt leaves the preference off with a persistent status", async () => {
    FakeNotification.requestPermission.mockResolvedValue("default");
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);
    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));
    expect(prefsStore.getState().notifications.os).toBe(false);
    expect(screen.getByTestId("notification-availability").getAttribute("role")).toBe("status");
    expect(toastKinds()).toEqual(["warning"]);
  });

  test("turning ON while permission is 'default' requests permission; granted commits true without a toast", async () => {
    FakeNotification.permission = "default";
    FakeNotification.requestPermission.mockImplementation(async () => {
      FakeNotification.permission = "granted";
      return "granted";
    });
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);

    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));

    expect(FakeNotification.requestPermission).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(prefsStore.getState().notifications.os).toBe(true));
    expect(toastKinds()).toEqual([]);
    expect(screen.queryByRole("alert")).toBeNull();
    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));
    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));
    expect(FakeNotification.requestPermission).toHaveBeenCalledTimes(1);
  });

  test("turning ON while permission is 'default' and the user denies: reverts to false, warning toast, no commit", async () => {
    FakeNotification.permission = "default";
    FakeNotification.requestPermission.mockImplementation(async () => {
      FakeNotification.permission = "denied";
      return "denied";
    });
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);

    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));

    await waitFor(() => expect(toastKinds()).toEqual(["warning"]));
    expect(prefsStore.getState().notifications.os).toBe(false);
    expect(screen.getByRole("switch", { name: "Desktop notifications" }).getAttribute("aria-checked")).toBe("false");
    expect(screen.getByTestId("notification-availability").getAttribute("role")).toBe("status");
    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));
    expect(FakeNotification.requestPermission).toHaveBeenCalledTimes(1);
    expect(prefsStore.getState().notifications.os).toBe(false);
  });

  test("a rejected permission request rolls back with visible alert and supports an explicit retry", async () => {
    FakeNotification.permission = "default";
    FakeNotification.requestPermission.mockRejectedValue(new Error("blocked"));
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);

    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));

    expect(screen.getByTestId("notification-availability").getAttribute("role")).toBe("alert");
    expect(prefsStore.getState().notifications.os).toBe(false);
    expect(toastKinds()).toEqual(["warning"]);
    FakeNotification.requestPermission.mockImplementation(async () => {
      FakeNotification.permission = "granted";
      return "granted";
    });
    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));
    expect(FakeNotification.requestPermission).toHaveBeenCalledTimes(2);
    expect(prefsStore.getState().notifications.os).toBe(true);
    expect(screen.queryByTestId("notification-availability")).toBeNull();
  });

  test("turning ON when permission is already 'granted' commits unconditionally without prompting again", async () => {
    FakeNotification.permission = "granted";
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);

    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));

    expect(FakeNotification.requestPermission).not.toHaveBeenCalled();
    expect(prefsStore.getState().notifications.os).toBe(true);
    expect(toastKinds()).toEqual([]);
  });

  test("blocked permissions disable the switch and prevent saving or re-prompting", async () => {
    FakeNotification.permission = "denied";
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);

    expect(screen.getByTestId("notification-availability").getAttribute("role")).toBe("status");
    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));

    expect(FakeNotification.requestPermission).not.toHaveBeenCalled();
    expect(prefsStore.getState().notifications.os).toBe(false);
    expect(screen.getByRole("switch", { name: "Desktop notifications" }).hasAttribute("disabled")).toBe(true);
    expect(toastKinds()).toEqual([]);
  });

  test("turning OFF never requests permission, and commits unconditionally", async () => {
    prefsStore.getState().setNotification("os", true);
    FakeNotification.permission = "granted";
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);

    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));

    expect(FakeNotification.requestPermission).not.toHaveBeenCalled();
    expect(prefsStore.getState().notifications.os).toBe(false);
    expect(toastKinds()).toEqual([]);
  });

  test("unsupported browsers disable the switch and hide desktop-only scope", async () => {
    // @ts-expect-error simulate a browser with no Notification global
    delete globalThis.Notification;
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);

    await user.click(screen.getByRole("switch", { name: "Desktop notifications" }));

    expect(prefsStore.getState().notifications.os).toBe(false);
    expect(screen.getByRole("switch", { name: "Desktop notifications" }).hasAttribute("disabled")).toBe(true);
    expect(screen.queryAllByRole("radio")).toEqual([]);
    expect(screen.getByTestId("notification-availability").getAttribute("role")).toBe("status");
    expect(toastKinds()).toEqual([]);
  });
});

describe("Alert for", () => {
  test("choosing Everything needing me persists without a toast", async () => {
    prefsStore.getState().setNotification("sound", true);
    const user = userEvent.setup();
    renderWithToasts(<NotificationsSection />);

    await user.click(screen.getByRole("radio", { name: "Everything needing me" }));

    expect(prefsStore.getState().notificationsLoudScope).toBe("all");
    expect(toastKinds()).toEqual([]);
  });
});
