import { useId, useState } from "react";
import { AttachIcon } from "../../panes/session/composer/attachments/AttachIcon";
import { SteerIcon } from "../../panes/session/composer/SteerIcon";
import { StopIcon } from "../../panes/session/composer/StopIcon";
import { useInlineStopReady } from "../../panes/session/composer/useInlineStopReady";
import { IconButton, PromptCard, SendIcon, Textarea, Tooltip } from "../../widgets";
import { GallerySection } from "../GallerySection";
import styles from "./promptcard.module.css";

function LiveCard({
  initialDraft = "",
  initiallyWorking = false,
}: {
  initialDraft?: string;
  initiallyWorking?: boolean;
}) {
  const [value, setValue] = useState(initialDraft);
  const [working, setWorking] = useState(initiallyWorking);
  const ready = Boolean(value.trim());
  const showStop = working && !ready;
  const sessionId = useId();
  const stopReady = useInlineStopReady(sessionId, showStop ? "stop" : "send");
  const label = working ? "Working" : "Idle";
  return (
    <div className={styles.case}>
      <p className={styles.caseLabel}>{label}</p>
      <PromptCard
        folded={!ready}
        field={
          <Textarea
            value={value}
            onChange={(e) => setValue(e.target.value)}
            autoGrow
            minLines={1}
            seamless
            placeholder="Message…"
            aria-label={`Message (${label})`}
          />
        }
        leading={
          <IconButton
            label="Attach image"
            icon={<AttachIcon />}
            variant="quiet"
            size="xs"
            disabled
            disabledReason="Attachments are unavailable in this example"
          />
        }
        actions={
          <>
            {working && ready && (
              <Tooltip label="Interrupt and redirect now">
                <IconButton
                  size="xs"
                  data-compact-action=""
                  data-verb="steer"
                  variant="quiet"
                  label="Steer"
                  icon={<SteerIcon />}
                  onClick={() => setValue("")}
                />
              </Tooltip>
            )}
            {showStop ? (
              <Tooltip key="stop" label="Stop the current turn">
                <IconButton
                  size="xs"
                  data-compact-action=""
                  data-verb="stop"
                  variant="quiet"
                  label="Stop"
                  icon={<StopIcon />}
                  disabled={!stopReady}
                  onClick={() => setWorking(false)}
                />
              </Tooltip>
            ) : (
              <Tooltip key="send" label={working ? "Queue until the agent stops" : "Send now"}>
                <IconButton
                  size="xs"
                  data-compact-action=""
                  label="Send"
                  icon={<SendIcon />}
                  disabled={!ready}
                  onClick={() => {
                    setValue("");
                    setWorking(true);
                  }}
                />
              </Tooltip>
            )}
          </>
        }
      />
    </div>
  );
}

function NewSessionCard() {
  const [prompt, setPrompt] = useState("");
  return (
    <div className={styles.case}>
      <p className={styles.caseLabel}>New session</p>
      <PromptCard
        field={
          <Textarea
            value={prompt}
            onChange={(event) => setPrompt(event.target.value)}
            autoGrow
            seamless
            minLines={6}
            placeholder="What should the agent work on?"
            aria-label="Prompt (gallery)"
          />
        }
      />
    </div>
  );
}

export default function PromptCardGallerySection() {
  return (
    <GallerySection
      title="PromptCard"
      note="Type or clear a draft to switch actions. Send, Steer and Stop change only the example."
    >
      <LiveCard initialDraft="Check the rounding tests." />
      <LiveCard initiallyWorking />
      <LiveCard initiallyWorking initialDraft="Include the boundary cases." />
      <NewSessionCard />
    </GallerySection>
  );
}
