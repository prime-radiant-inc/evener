import type { LucideIcon } from "lucide-react";
import Activity from "lucide-react/icons/activity";
import BookOpen from "lucide-react/icons/book-open";
import Bookmark from "lucide-react/icons/bookmark";
import Check from "lucide-react/icons/check";
import ChevronsDownUp from "lucide-react/icons/chevrons-down-up";
import FileText from "lucide-react/icons/file-text";
import Folder from "lucide-react/icons/folder";
import Globe from "lucide-react/icons/globe";
import Info from "lucide-react/icons/info";
import Link from "lucide-react/icons/link";
import ListChecks from "lucide-react/icons/list-checks";
import MessageCircleQuestion from "lucide-react/icons/message-circle-question-mark";
import Pencil from "lucide-react/icons/pencil";
import ScrollText from "lucide-react/icons/scroll-text";
import Search from "lucide-react/icons/search";
import Send from "lucide-react/icons/send";
import Shield from "lucide-react/icons/shield";
import Sparkles from "lucide-react/icons/sparkles";
import Terminal from "lucide-react/icons/terminal";
import TriangleAlert from "lucide-react/icons/triangle-exclamation-point";
import User from "lucide-react/icons/user";
import Wrench from "lucide-react/icons/wrench";
import X from "lucide-react/icons/x";
import { ICON_STROKE } from "../internal/iconStroke";
import { requireClass } from "../internal/requireClass";
import styles from "./toolicon.module.css";

// The transcript row-kind icon: one small line-art glyph per tool FAMILY,
// plus the thinking row's thought bubble, drawn from the icon family's 24-unit
// grid in the same grammar as widgets/chevron (stroke currentColor, one
// optical weight at every size, round caps/joins, fill none, square block
// box) so every icon in the app reads as one family and a consumer's own ink
// token governs the colour.

export type ToolIconKind =
  | "terminal"
  | "file"
  | "memory"
  | "edit"
  | "search"
  | "folder"
  | "globe"
  | "link"
  | "ask"
  | "tasks"
  | "delegate"
  | "transcript"
  | "job"
  | "send"
  | "skill"
  | "fold"
  | "person"
  | "wrench"
  | "thought"
  | "check"
  | "cross"
  | "alert"
  | "info"
  | "mark"
  | "shield";

/** A family icon or a custom drawing on the same 24-unit grid. */
type ToolIconDrawing = { icon: LucideIcon } | { path: string };

// Two level bars (an equals sign) on the family's 24-unit grid: the rail's
// brand tile and the transcript's agent avatar both draw the evener mark from
// here, so the two are one mark.
const MARK_PATH = "M5.25 8.625H18.75 M5.25 15.375H18.75";

export const GLYPHS: Record<ToolIconKind, ToolIconDrawing> = {
  terminal: { icon: Terminal },
  file: { icon: FileText },
  // A ribbon (what a session keeps): memory writes outlive the turn.
  memory: { icon: Bookmark },
  edit: { icon: Pencil },
  search: { icon: Search },
  folder: { icon: Folder },
  globe: { icon: Globe },
  link: { icon: Link },
  ask: { icon: MessageCircleQuestion },
  tasks: { icon: ListChecks },
  // The AI agent, paired with User for the human.
  delegate: { icon: Sparkles },
  // A scroll (the conversation itself): the transcript.
  transcript: { icon: ScrollText },
  // A watched process has a pulse.
  job: { icon: Activity },
  send: { icon: Send },
  // The playbook the agent follows.
  skill: { icon: BookOpen },
  fold: { icon: ChevronsDownUp },
  person: { icon: User },
  wrench: { icon: Wrench },
  // Scalloped cloud and two trailing dots, drawn for the 14px rail.
  thought: {
    path: "M7 16a5 5 0 0 1-1.5-9.77 5 5 0 0 1 8.9-1.9 4.5 4.5 0 0 1 6 4.17A4.5 4.5 0 0 1 17 16H7Z M9 19a1 1 0 1 0 2 0a1 1 0 1 0-2 0 M5.5 22h.2",
  },
  check: { icon: Check },
  cross: { icon: X },
  alert: { icon: TriangleAlert },
  info: { icon: Info },
  mark: { path: MARK_PATH },
  shield: { icon: Shield },
};

export interface ToolIconProps {
  kind: ToolIconKind;
  /** Box edge in px. Square by construction - see this widget's own test. */
  size?: number;
  /** A state hue for a glyph whose colour IS the state: working, needs you,
   * failed. Omitted, the icon inherits the surrounding ink. */
  tone?: ToolIconTone;
}

export type ToolIconTone = "alive" | "attention" | "danger";

const TONE_CLASS: Record<ToolIconTone, string> = {
  alive: requireClass(styles.toneAlive, "toolicon.module.css", "toneAlive"),
  attention: requireClass(styles.toneAttention, "toolicon.module.css", "toneAttention"),
  danger: requireClass(styles.toneDanger, "toolicon.module.css", "toneDanger"),
};

// 14px: the same edge Chevron, CloseIcon and BackIcon use, so every icon in
// the app occupies one box size unless it has a reason not to.
const DEFAULT_SIZE = 14;

// Shared by both renderings: decorative (the row's text already names the
// action), never focusable, and a block box - an inline SVG would sit in a
// line box taller than itself and undo the square box.
const DECORATIVE = {
  "aria-hidden": "true",
  focusable: "false",
  style: { display: "block" },
} as const;

export function ToolIcon({ kind, size = DEFAULT_SIZE, tone }: ToolIconProps) {
  const className = tone === undefined ? undefined : TONE_CLASS[tone];
  const drawing = GLYPHS[kind];
  if ("icon" in drawing) {
    const Glyph = drawing.icon;
    return (
      <Glyph
        {...DECORATIVE}
        className={className}
        data-tone={tone}
        size={size}
        strokeWidth={ICON_STROKE}
        nonScalingStroke
      />
    );
  }
  return (
    <svg
      aria-hidden="true"
      focusable="false"
      style={{ display: "block" }}
      className={className}
      data-tone={tone}
      viewBox="0 0 24 24"
      width={size}
      height={size}
      fill="none"
      stroke="currentColor"
      strokeWidth={ICON_STROKE}
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      <path d={drawing.path} vectorEffect="non-scaling-stroke" />
    </svg>
  );
}
