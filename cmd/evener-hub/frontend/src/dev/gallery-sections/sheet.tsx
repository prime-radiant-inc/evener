import { useState } from "react";
import { Button, IconButton, Sheet, type SheetSide, ToolIcon } from "../../widgets";
import { GallerySection } from "../GallerySection";
import styles from "./sheet.module.css";

function sheetDescription(side: SheetSide, hideHeader: boolean): string {
  if (hideHeader) {
    return "Omits the visible header and Close button when an external edge gutter owns navigation and dismiss controls, keeping a visually-hidden h2 heading for aria-labelledby.";
  }
  if (side === "bottom") {
    return "Slides up from the bottom edge. On a coarse pointer, swipe down from the grab pill, the header, or an unscrolled body to dismiss; the pill itself is decorative. Escape, scrim click, and the close button all close it.";
  }
  return `Slides in from the ${side} edge. Escape, scrim click, and the close button all close it.`;
}

// Same open-by-default, contained-frame approach as dialog.tsx (Sheet
// shares Dialog's exact contract) - see this task's report.
function SheetDemo({ side, hideHeader = false }: { side: SheetSide; hideHeader?: boolean }) {
  const [open, setOpen] = useState(true);
  const [showDetails, setShowDetails] = useState(false);
  const description = sheetDescription(side, hideHeader);

  return (
    <div className={styles.demoFrame}>
      {!open && (
        <Button variant="quiet" size="sm" onClick={() => setOpen(true)}>
          Reopen
        </Button>
      )}
      <Sheet
        side={side}
        open={open}
        onClose={() => setOpen(false)}
        title={hideHeader ? `Side: ${side} (hidden header)` : `Side: ${side}`}
        hideHeader={hideHeader}
        headerActions={
          side === "left" && !hideHeader ? (
            <IconButton
              label="Sheet details"
              icon={<ToolIcon kind="info" />}
              variant="quiet"
              aria-pressed={showDetails}
              onClick={() => setShowDetails((shown) => !shown)}
            />
          ) : undefined
        }
        footer={
          <Button variant="primary" onClick={() => setOpen(false)}>
            Done
          </Button>
        }
      >
        <p>{description}</p>
        {side === "left" && !hideHeader && showDetails && <p>Header actions share the title row with Close.</p>}
      </Sheet>
    </div>
  );
}

export default function SheetGallerySection() {
  return (
    <GallerySection
      title="Sheet"
      flips={[
        <SheetDemo key="right" side="right" />,
        <SheetDemo key="bottom" side="bottom" />,
        <SheetDemo key="left" side="left" />,
        <SheetDemo key="left-hidden-header" side="left" hideHeader />,
      ]}
    />
  );
}
