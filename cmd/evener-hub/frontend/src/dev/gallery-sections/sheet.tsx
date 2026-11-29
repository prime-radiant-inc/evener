import { useState } from "react";
import { SidebarIcon } from "../../shell/rail/railIcons";
import { Button, IconButton, Sheet, type SheetSide, ToolIcon } from "../../widgets";
import { OverlayPortalContext } from "../../widgets/dialog/OverlayPanel";
import { GallerySection } from "../GallerySection";
import styles from "./sheet.module.css";

function sheetDescription(side: SheetSide, hideHeader: boolean, leadingDismiss: boolean): string {
  if (hideHeader) {
    return "Omits the visible header and Close button when an external edge gutter owns navigation and dismiss controls, keeping a visually-hidden h2 heading for aria-labelledby.";
  }
  if (leadingDismiss) {
    return "Places a size='md' dismiss button before the h2 title so a left navigation drawer's toggle aligns with its top-bar opener, keeping header actions trailing.";
  }
  if (side === "bottom") {
    return "Slides up from the bottom edge. On a coarse pointer, swipe down from the grab pill, the header, or an unscrolled body to dismiss; the pill itself is decorative. Escape, scrim click, and the close button all close it.";
  }
  return `Slides in from the ${side} edge. Escape, scrim click, and the close button all close it.`;
}

function sheetTitle(side: SheetSide, hideHeader: boolean, leadingDismiss: boolean): string {
  if (hideHeader) return `Side: ${side} (hidden header)`;
  if (leadingDismiss) return `Side: ${side} (leading dismiss)`;
  return `Side: ${side}`;
}

// Same open-by-default, contained-frame approach as dialog.tsx (Sheet
// shares Dialog's exact contract) - see this task's report.
function SheetDemo({
  side,
  hideHeader = false,
  leadingDismiss = false,
}: {
  side: SheetSide;
  hideHeader?: boolean;
  leadingDismiss?: boolean;
}) {
  const [open, setOpen] = useState(true);
  const [showDetails, setShowDetails] = useState(false);
  const description = sheetDescription(side, hideHeader, leadingDismiss);
  const title = sheetTitle(side, hideHeader, leadingDismiss);

  return (
    <div className={styles.demoFrame}>
      {!open && (
        <Button variant="quiet" size="sm" onClick={() => setOpen(true)}>
          Reopen
        </Button>
      )}
      <OverlayPortalContext.Provider value={false}>
        <Sheet
          side={side}
          open={open}
          onClose={() => setOpen(false)}
          title={title}
          hideHeader={hideHeader}
          dismissControl={
            leadingDismiss ? { placement: "leading", icon: <SidebarIcon />, label: "Hide Sessions" } : undefined
          }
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
      </OverlayPortalContext.Provider>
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
        <SheetDemo key="left-leading-dismiss" side="left" leadingDismiss />,
        <SheetDemo key="left-hidden-header" side="left" hideHeader />,
      ]}
    />
  );
}
