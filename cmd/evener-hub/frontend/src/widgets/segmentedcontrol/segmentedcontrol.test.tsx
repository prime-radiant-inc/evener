import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { describe, expect, test, vi } from "vitest";
import { SegmentedControl } from "./index";

const OPTIONS = [
  { value: "chat", label: "Chat" },
  { value: "intent", label: "Intent" },
  { value: "tools", label: "Tools" },
  { value: "activity", label: "Activity" },
  { value: "full", label: "Full", accessibleLabel: "Full detail" },
  { value: "custom", label: "Custom" },
] as const;

function Harness({
  initial = "tools",
  disabled = false,
  onChange,
}: {
  initial?: string;
  disabled?: boolean;
  onChange?(value: string): void;
}) {
  const [value, setValue] = useState(initial);
  return (
    <SegmentedControl
      id="detail-level"
      aria-describedby="detail-help"
      label="Transcript detail"
      value={value}
      options={OPTIONS}
      onChange={(next) => {
        setValue(next);
        onChange?.(next);
      }}
      disabled={disabled}
      fullWidth
    />
  );
}

function NavigationHarness({ onChange }: { onChange?: (value: string) => void }) {
  const [value, setValue] = useState("one");
  const options = [
    { value: "one", label: "One" },
    { value: "two", label: "Two", disabled: true },
    { value: "three", label: "Three" },
  ];
  return (
    <SegmentedControl
      label="Choice"
      value={value}
      options={options}
      onChange={(next) => {
        setValue(next);
        onChange?.(next);
      }}
    />
  );
}

describe("validation and accessible structure", () => {
  test("renders two and six options", () => {
    render(
      <SegmentedControl
        label="Theme"
        value="dark"
        options={[
          { value: "dark", label: "Dark" },
          { value: "light", label: "Light" },
        ]}
        onChange={() => {}}
      />,
    );
    expect(screen.getAllByRole("radio")).toHaveLength(2);
    cleanup();
    render(<Harness />);
    expect(screen.getAllByRole("radio")).toHaveLength(6);
  });

  test.each([
    ["one option", [{ value: "only", label: "Only" }], "only", "two through six options"],
    [
      "seven options",
      Array.from({ length: 7 }, (_, index) => ({ value: String(index), label: String(index) })),
      "0",
      "two through six options",
    ],
    [
      "duplicate values",
      [
        { value: "same", label: "One" },
        { value: "same", label: "Two" },
      ],
      "same",
      "values must be unique",
    ],
    [
      "unmatched value",
      [
        { value: "one", label: "One" },
        { value: "two", label: "Two" },
      ],
      "missing",
      "value must match exactly one option",
    ],
  ])("throws for %s", (_case, options, value, message) => {
    expect(() =>
      render(<SegmentedControl label="Choice" value={value} options={options} onChange={() => {}} />),
    ).toThrow(message);
  });

  test.each([
    [
      "empty group label",
      "   ",
      [
        { value: "one", label: "One" },
        { value: "two", label: "Two" },
      ],
      "non-empty group label",
    ],
    [
      "empty option label",
      "Choice",
      [
        { value: "one", label: "   " },
        { value: "two", label: "Two" },
      ],
      "visible labels",
    ],
    [
      "empty accessible label",
      "Choice",
      [
        { value: "one", label: "One", accessibleLabel: "   " },
        { value: "two", label: "Two" },
      ],
      "accessible labels must be non-empty",
    ],
  ])("throws for %s", (_case, label, options, message) => {
    expect(() => render(<SegmentedControl label={label} value="one" options={options} onChange={() => {}} />)).toThrow(
      message,
    );
  });

  test("uses defaults and forwards group naming attributes", () => {
    render(<Harness />);
    const group = screen.getByRole("radiogroup", { name: "Transcript detail" });
    const label = screen.getByText("Transcript detail");
    expect(group.id).toBe("detail-level");
    expect(group.getAttribute("aria-labelledby")).toBe(label.id);
    expect(group.getAttribute("aria-describedby")).toBe("detail-help");
    expect(group.getAttribute("aria-orientation")).toBe("horizontal");
    expect(group.className).toContain("fullWidth");
    expect(screen.getByRole("radio", { name: "Tools" }).getAttribute("tabindex")).toBe("0");
    expect(screen.getAllByRole("radio").filter((radio) => radio.getAttribute("aria-checked") === "true")).toHaveLength(
      1,
    );
  });

  test("defaults to md density and intrinsic width when optional props are omitted", () => {
    render(
      <SegmentedControl
        label="Theme"
        value="dark"
        options={[
          { value: "dark", label: "Dark" },
          { value: "light", label: "Light" },
        ]}
        onChange={() => {}}
      />,
    );
    const group = screen.getByRole("radiogroup", { name: "Theme" });
    expect(group.className).not.toContain("fullWidth");
    expect(group.style.inlineSize).toBe("");
    expect(screen.getByRole("radio", { name: "Dark" }).className).toContain("md");
  });

  test("the small size replaces the default density", () => {
    render(
      <SegmentedControl
        label="Theme"
        value="dark"
        size="sm"
        options={[
          { value: "dark", label: "Dark" },
          { value: "light", label: "Light" },
        ]}
        onChange={() => {}}
      />,
    );
    for (const radio of screen.getAllByRole("radio")) {
      expect(radio.className).toContain("sm");
      expect(radio.className).not.toContain("md");
    }
  });

  test("generates a group id and labels Full with its complete accessible name", () => {
    render(<SegmentedControl label="Details" value="full" options={OPTIONS} onChange={() => {}} />);
    const group = screen.getByRole("radiogroup", { name: "Details" });
    const full = screen.getByRole("radio", { name: "Full detail" });
    expect(group.id).toBeTruthy();
    expect(group.getAttribute("aria-labelledby")).toBeTruthy();
    expect(full.textContent).toBe("Full");
    expect(screen.queryByRole("radio", { name: "Full" })).toBeNull();
    expect(full.getAttribute("title")).toBeNull();
  });
});

describe("selection and roving focus", () => {
  test("clicks options, activates natively with Enter/Space, and does not duplicate current selection", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    render(<Harness onChange={onChange} />);
    const tools = screen.getByRole("radio", { name: "Tools" });
    await user.click(tools);
    expect(onChange).not.toHaveBeenCalled();
    await user.click(screen.getByRole("radio", { name: "Activity" }));
    expect(onChange).toHaveBeenLastCalledWith("activity");
    const full = screen.getByRole("radio", { name: "Full detail" });
    full.focus();
    await user.keyboard(" ");
    expect(onChange).toHaveBeenNthCalledWith(2, "full");
    expect(full.getAttribute("aria-checked")).toBe("true");
    const activity = screen.getByRole("radio", { name: "Activity" });
    activity.focus();
    await user.keyboard("{Enter}");
    expect(onChange).toHaveBeenCalledTimes(3);
    expect(onChange).toHaveBeenNthCalledWith(3, "activity");
    await user.keyboard(" ");
    expect(onChange).toHaveBeenCalledTimes(3);
  });

  test("Right/Down/Left/Up wrap, skip disabled options, select, and focus once", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    render(<NavigationHarness onChange={onChange} />);
    const one = screen.getByRole("radio", { name: "One" });
    const three = screen.getByRole("radio", { name: "Three" });
    one.focus();
    await user.keyboard("{ArrowRight}");
    expect(document.activeElement).toBe(three);
    expect(three.getAttribute("aria-checked")).toBe("true");
    await user.keyboard("{ArrowDown}");
    expect(document.activeElement).toBe(one);
    await user.keyboard("{ArrowLeft}");
    expect(document.activeElement).toBe(three);
    await user.keyboard("{ArrowUp}");
    expect(document.activeElement).toBe(one);
    expect(onChange).toHaveBeenCalledTimes(4);
  });

  test("Home and End choose first and last enabled options", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    render(<Harness initial="activity" onChange={onChange} />);
    const activity = screen.getByRole("radio", { name: "Activity" });
    activity.focus();
    await user.keyboard("{End}");
    const custom = screen.getByRole("radio", { name: "Custom" });
    expect(document.activeElement).toBe(custom);
    expect(custom.getAttribute("aria-checked")).toBe("true");
    expect(onChange).toHaveBeenCalledTimes(1);
    expect(onChange).toHaveBeenLastCalledWith("custom");
    await user.keyboard("{Home}");
    const chat = screen.getByRole("radio", { name: "Chat" });
    expect(document.activeElement).toBe(chat);
    expect(chat.getAttribute("aria-checked")).toBe("true");
    expect(onChange).toHaveBeenCalledTimes(2);
    expect(onChange).toHaveBeenLastCalledWith("chat");
  });

  test("autoFocus enters the selected option rather than the group", async () => {
    render(
      <SegmentedControl
        label="Choice"
        value="two"
        options={[
          { value: "one", label: "One" },
          { value: "two", label: "Two" },
        ]}
        onChange={() => {}}
        autoFocus
      />,
    );
    const selected = screen.getByRole("radio", { name: "Two" });
    await waitFor(() => expect(document.activeElement).toBe(selected));
    expect(document.activeElement).not.toBe(screen.getByRole("radiogroup"));
  });

  test("autoFocus falls back to the roving tab stop when the selected option is disabled", async () => {
    render(
      <SegmentedControl
        label="Choice"
        value="two"
        options={[
          { value: "one", label: "One" },
          { value: "two", label: "Two", disabled: true },
        ]}
        onChange={() => {}}
        autoFocus
      />,
    );
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("radio", { name: "One" })));
  });

  test("leaves the reader's focus alone without autoFocus", () => {
    const outside = document.body.appendChild(document.createElement("button"));
    try {
      outside.focus();
      render(
        <SegmentedControl
          label="Choice"
          value="one"
          options={[
            { value: "one", label: "One" },
            { value: "two", label: "Two" },
          ]}
          onChange={() => {}}
        />,
      );
      expect(document.activeElement).toBe(outside);
    } finally {
      outside.remove();
    }
  });
});

describe("disabled behavior and form safety", () => {
  test("uses the first enabled tab stop when the selected option is disabled", () => {
    render(
      <SegmentedControl
        label="Choice"
        value="two"
        options={[
          { value: "one", label: "One" },
          { value: "two", label: "Two", disabled: true },
        ]}
        onChange={() => {}}
      />,
    );
    expect(screen.getByRole("radio", { name: "Two" }).getAttribute("aria-checked")).toBe("true");
    expect(screen.getByRole("radio", { name: "Two" }).getAttribute("tabindex")).toBe("-1");
    expect(screen.getByRole("radio", { name: "One" }).getAttribute("tabindex")).toBe("0");
  });

  test("group disablement is native, semantic, and has no tab stop", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    render(<Harness disabled onChange={onChange} />);
    const group = screen.getByRole("radiogroup");
    expect(group.getAttribute("aria-disabled")).toBe("true");
    for (const radio of screen.getAllByRole("radio")) {
      expect((radio as HTMLButtonElement).disabled).toBe(true);
      expect(radio.getAttribute("tabindex")).toBe("-1");
    }
    const option = screen.getByRole("radio", { name: "Tools" });
    await user.click(option);
    option.focus();
    await user.keyboard("{Enter}");
    await user.keyboard(" ");
    fireEvent.click(option);
    expect(onChange).not.toHaveBeenCalled();
  });

  test("all-disabled groups have no tab stop", () => {
    render(
      <SegmentedControl
        label="Choice"
        value="one"
        options={[
          { value: "one", label: "One", disabled: true },
          { value: "two", label: "Two", disabled: true },
        ]}
        onChange={() => {}}
      />,
    );
    expect(screen.getAllByRole("radio").every((radio) => radio.getAttribute("tabindex") === "-1")).toBe(true);
  });

  test("never submits the containing form", async () => {
    const user = userEvent.setup();
    const onSubmit = vi.fn();
    render(
      <form onSubmit={onSubmit}>
        <Harness />
      </form>,
    );
    const option = screen.getByRole("radio", { name: "Activity" });
    await user.click(option);
    option.focus();
    await user.keyboard("{Enter}");
    expect(onSubmit).not.toHaveBeenCalled();
  });
});

describe("stacked detail", () => {
  const detailed = [
    { value: "agents", label: "Agents", detail: "1/9", accessibleLabel: "Agents, 1 of 9 active" },
    { value: "jobs", label: "Jobs", detail: "2/4" },
    { value: "about", label: "About" },
  ];

  test("renders the detail as its own element and keeps the accessible name", () => {
    render(<SegmentedControl label="Kind" value="jobs" options={detailed} onChange={() => {}} />);
    const agents = screen.getByRole("radio", { name: "Agents, 1 of 9 active" });
    const spans = agents.querySelectorAll("span");
    expect(spans).toHaveLength(2);
    expect(spans[0]?.textContent).toBe("Agents");
    expect(spans[1]?.textContent).toBe("1/9");
    expect(screen.getByRole("radio", { name: "Jobs" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "About" }).querySelectorAll("span")).toHaveLength(1);
  });

  test("gives every option room for a second line when a detail exists", () => {
    const { unmount } = render(<SegmentedControl label="Kind" value="jobs" options={detailed} onChange={() => {}} />);
    for (const radio of screen.getAllByRole("radio")) {
      expect(radio.className).toContain("stacked");
      expect(radio.className).not.toMatch(/\b(sm|md)\b/);
    }
    unmount();
    render(<SegmentedControl label="Kind" value="chat" options={OPTIONS} onChange={() => {}} />);
    for (const radio of screen.getAllByRole("radio")) expect(radio.className).not.toContain("stacked");
  });
});

describe("wrap layout", () => {
  const wrapped = [
    { value: "agents", label: "Agents", detail: "18/1069" },
    { value: "about", label: "About" },
  ];

  test("marks the option and every text line for wrapping", () => {
    render(<SegmentedControl label="Kind" value="agents" options={wrapped} onChange={() => {}} wrap />);
    const agents = screen.getByRole("radio", { name: "Agents" });
    expect(agents.className).toContain("wrap");
    expect([...agents.querySelectorAll("span")].every((span) => span.className.includes("wrap"))).toBe(true);
    expect(screen.getByRole("radio", { name: "About" }).querySelector("span")?.className).toContain("wrap");
  });

  test("keeps the default ellipsis layout without the prop", () => {
    render(<SegmentedControl label="Kind" value="agents" options={wrapped} onChange={() => {}} />);
    const agents = screen.getByRole("radio", { name: "Agents" });
    expect(agents.className).not.toContain("wrap");
    expect(agents.querySelector("span")?.className).not.toContain("wrap");
  });
});

describe("thumb", () => {
  function thumbOf(group: HTMLElement): HTMLElement {
    const thumb = group.querySelector('[aria-hidden="true"]');
    if (!(thumb instanceof HTMLElement)) throw new Error("no thumb");
    return thumb;
  }

  test("one hidden thumb follows the chosen option's position", async () => {
    const user = userEvent.setup();
    render(<Harness />);
    const group = screen.getByRole("radiogroup");
    const thumb = thumbOf(group);
    expect(group.querySelectorAll('[aria-hidden="true"]')).toHaveLength(1);
    expect(thumb.style.getPropertyValue("--segmented-index")).toBe("2");
    await user.click(screen.getByRole("radio", { name: "Activity" }));
    expect(thumbOf(group)).toBe(thumb);
    expect(thumb.style.getPropertyValue("--segmented-index")).toBe("3");
    await user.click(screen.getByRole("radio", { name: "Chat" }));
    expect(thumb.style.getPropertyValue("--segmented-index")).toBe("0");
  });

  test("dims with the group and under a disabled chosen option, and not otherwise", () => {
    const { rerender } = render(
      <SegmentedControl
        label="Choice"
        value="one"
        options={[
          { value: "one", label: "One" },
          { value: "two", label: "Two" },
        ]}
        onChange={() => {}}
      />,
    );
    const thumb = () => thumbOf(screen.getByRole("radiogroup"));
    expect(thumb().hasAttribute("data-disabled")).toBe(false);
    rerender(
      <SegmentedControl
        label="Choice"
        value="one"
        options={[
          { value: "one", label: "One" },
          { value: "two", label: "Two" },
        ]}
        onChange={() => {}}
        disabled
      />,
    );
    expect(thumb().hasAttribute("data-disabled")).toBe(true);
    rerender(
      <SegmentedControl
        label="Choice"
        value="one"
        options={[
          { value: "one", label: "One", disabled: true },
          { value: "two", label: "Two" },
        ]}
        onChange={() => {}}
      />,
    );
    expect(thumb().hasAttribute("data-disabled")).toBe(true);
  });
});
