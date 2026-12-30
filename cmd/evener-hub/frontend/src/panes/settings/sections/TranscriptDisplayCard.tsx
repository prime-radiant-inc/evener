import {
  contentSummary,
  type HubTranscriptDisplayDefault,
  type TranscriptDisplayCategory,
  type TranscriptDisplayConfigV1,
  type ViewportClass,
  visibleCategoryInventory,
} from "@evener/appwire-client";
import { useState } from "react";
import { makeTranscriptPreviewModel } from "../../../transcriptDisplay/previewFixture";
import { Button, Card, Disclosure, InlineNotice } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import { TranscriptBody } from "../../session/transcript/TranscriptBody";
import { TranscriptDetailEditor } from "../../session/transcript/TranscriptDetailEditor";
import { SectionStatus } from "./sectionStatus";
import styles from "./transcriptDisplayCard.module.css";

export interface TranscriptDisplayCardProps {
  layout: ViewportClass;
  confirmed: HubTranscriptDisplayDefault;
  draft?: TranscriptDisplayConfigV1;
  localOverride?: TranscriptDisplayConfigV1;
  saveState: "idle" | "saving" | "error";
  error?: string;
  disabled?: boolean;
  onChange(config: TranscriptDisplayConfigV1): void;
  onRetry(): void;
  onClearLocal(): void;
}

const CLASS = {
  content: requireClass(styles.content, "transcriptDisplayCard.module.css", "content"),
  heading: requireClass(styles.heading, "transcriptDisplayCard.module.css", "heading"),
  controls: requireClass(styles.controls, "transcriptDisplayCard.module.css", "controls"),
  preview: requireClass(styles.preview, "transcriptDisplayCard.module.css", "preview"),
  example: requireClass(styles.example, "transcriptDisplayCard.module.css", "example"),
  mobileCanvas: requireClass(styles.mobileCanvas, "transcriptDisplayCard.module.css", "mobileCanvas"),
  inventory: requireClass(styles.inventory, "transcriptDisplayCard.module.css", "inventory"),
  inventoryRow: requireClass(styles.inventoryRow, "transcriptDisplayCard.module.css", "inventoryRow"),
  scope: requireClass(styles.scope, "transcriptDisplayCard.module.css", "scope"),
};

const CATEGORY_LABELS: Readonly<Record<TranscriptDisplayCategory, string>> = {
  userMessages: "User messages",
  agentMessages: "Agent messages",
  criticalRows: "Critical rows",
  toolIntent: "Tool intent",
  toolCalls: "Tool calls",
  reasoning: "Reasoning",
  expandedDetails: "Expanded details",
  openThinking: "Open thinking by default",
  informationalNotices: "Informational notices",
  daemonSteering: "System steers",
  sharedNotes: "Shared-notes snapshots",
  roundTimings: "Round timings",
  tokenCounts: "Token counts",
  estimatedCost: "Estimated cost",
  systemEvents: "Low-level system events",
  promptEvents: "System prompt and prompt-loaded events",
  hookExits: "Hook exits",
};

function categoryList(categories: readonly TranscriptDisplayCategory[]): string {
  return categories.length === 0 ? "None" : categories.map((category) => CATEGORY_LABELS[category]).join(", ");
}

function layoutLabel(layout: ViewportClass): string {
  return layout === "desktop" ? "Desktop" : "Mobile";
}

// Keep the deterministic test fixture untouched. Anchor each mounted example
// to a recent turn and leave timings absent where the example has no measurement.
function createSampleConversation() {
  const model = makeTranscriptPreviewModel();
  const end = Date.now() - 60_000;
  const startedAt = new Date(end - model.workMillis).toISOString();
  const completedAt = new Date(end).toISOString();
  model.createdAt = startedAt;
  model.updatedAt = completedAt;
  model.lastFrameAt = end;
  for (const turn of model.turns) {
    turn.startedAt = startedAt;
    turn.completedAt = completedAt;
    for (const item of turn.items) {
      if (item.type === "reasoning") {
        delete item.startedAt;
        delete item.completedAt;
      } else {
        item.startedAt = item.type === "userMessage" ? startedAt : completedAt;
        item.completedAt = item.startedAt;
      }
      if (item.eventKind === "hook_completed") {
        const hook = item.exitCode === 0 ? "format" : "lint";
        if (item.raw && typeof item.raw === "object") item.raw = { ...item.raw, hook };
        item.text = item.exitCode === 0 ? "Formatting hook passed." : "Lint hook failed (exit 2).";
      }
    }
  }
  return model;
}

/**
 * A hub-default editor and production-shaped preview. The preview model is
 * created once per card so disclosure interactions remain local to this card,
 * while each card still receives an isolated TranscriptBody scope.
 */
export function TranscriptDisplayCard({
  layout,
  confirmed,
  draft,
  localOverride,
  saveState,
  error,
  disabled = false,
  onChange,
  onRetry,
  onClearLocal,
}: TranscriptDisplayCardProps) {
  const [technicalOpen, setTechnicalOpen] = useState(false);
  const [previewModel] = useState(createSampleConversation);
  const config = draft ?? confirmed.config;
  const inventory = visibleCategoryInventory(config);
  const name = layoutLabel(layout);
  const cardId = `transcript-display-card-${layout}`;

  return (
    <article data-testid={cardId} aria-labelledby={`${cardId}-heading`}>
      <Card data-settings-surface="">
        <div className={CLASS.content}>
          <header className={CLASS.heading}>
            <h2 id={`${cardId}-heading`}>{name} default</h2>
          </header>

          {localOverride === undefined ? (
            <p className={CLASS.scope} data-testid="transcript-display-scope" data-state="hub-default">
              This browser uses the shared {name.toLowerCase()} default.
            </p>
          ) : (
            <div className={CLASS.scope} data-testid="transcript-display-scope" data-state="local-override">
              <p>
                This browser uses {contentSummary(localOverride.content)}. Editing the shared default keeps that local
                choice.
              </p>
              <Button variant="secondary" onClick={onClearLocal}>
                Use shared default
              </Button>
            </div>
          )}

          <div className={CLASS.controls} data-testid={`transcript-display-controls-${layout}`}>
            <TranscriptDetailEditor value={config} onChange={onChange} compact={false} disabled={disabled} />
          </div>

          {saveState === "saving" && <SectionStatus>Saving hub default…</SectionStatus>}
          {saveState === "error" && (
            <InlineNotice
              tone="danger"
              action={
                <Button size="sm" variant="secondary" onClick={onRetry} disabled={disabled}>
                  Retry
                </Button>
              }
            >
              {error ?? "Could not save this hub default."}
            </InlineNotice>
          )}

          <section className={CLASS.preview} aria-labelledby={`${cardId}-example-heading`}>
            <div
              className={layout === "mobile" ? `${CLASS.example} ${CLASS.mobileCanvas}` : CLASS.example}
              data-testid={`transcript-display-preview-canvas-${layout}`}
            >
              <h3 id={`${cardId}-example-heading`}>Sample conversation</h3>
              <div data-conversation-preview="" data-testid={`transcript-display-preview-${layout}`}>
                <TranscriptBody
                  model={previewModel}
                  config={config}
                  surface="preview"
                  disclosureScope={`settings:transcript-display:${layout}`}
                  sessionRef={`settings-preview:${layout}`}
                />
              </div>
            </div>
            <Disclosure summary="Technical details" open={technicalOpen} onOpenChange={setTechnicalOpen}>
              <div className={CLASS.inventory}>
                <p>Hub revision {confirmed.revision}</p>
                <p className={CLASS.inventoryRow} data-inventory="shown" data-categories={inventory.visible.join(" ")}>
                  <strong>Shown:</strong> {categoryList(inventory.visible)}
                </p>
                <p className={CLASS.inventoryRow} data-inventory="hidden" data-categories={inventory.hidden.join(" ")}>
                  <strong>Hidden:</strong> {categoryList(inventory.hidden)}
                </p>
              </div>
            </Disclosure>
          </section>
        </div>
      </Card>
    </article>
  );
}

export default TranscriptDisplayCard;
