import { useState } from "react";
import { Button } from "../../widgets/button";
import { Dialog } from "../../widgets/dialog";
import { OverlayPortalContext } from "../../widgets/dialog/OverlayPanel";
import { GallerySection } from "../GallerySection";
import styles from "./dialog.module.css";

interface DialogDemoProps {
  title: string;
  danger?: boolean;
  customClasses?: boolean;
}

// Rendered open by default (open-by-default state, not a portal - see this
// task's report) inside a containing-block frame (dialog.module.css) so
// the demo stays inside its own box rather than covering the gallery. It
// stays genuinely interactive: closing it (Escape, scrim click, or the
// close button) reveals a "Reopen" affordance rather than leaving a dead
// gap, so every close path is still explorable.
function DialogDemo({ title, danger, customClasses }: DialogDemoProps) {
  const [open, setOpen] = useState(true);

  return (
    <div className={styles.demoFrame}>
      {!open && (
        <Button variant="quiet" size="sm" onClick={() => setOpen(true)}>
          Reopen
        </Button>
      )}
      <OverlayPortalContext.Provider value={false}>
        <Dialog
          open={open}
          onClose={() => setOpen(false)}
          title={title}
          panelClassName={customClasses ? styles.customPanel : undefined}
          bodyClassName={customClasses ? styles.customBody : undefined}
          footer={
            danger ? (
              <>
                <Button variant="quiet" onClick={() => setOpen(false)}>
                  Cancel
                </Button>
                <Button variant="danger" onClick={() => setOpen(false)}>
                  Delete session
                </Button>
              </>
            ) : (
              <Button variant="primary" onClick={() => setOpen(false)}>
                Done
              </Button>
            )
          }
        >
          <p>
            {danger
              ? "This permanently deletes the session and its transcript. This cannot be undone."
              : "This is the dialog body. It can hold any content - text, forms, lists."}
          </p>
        </Dialog>
      </OverlayPortalContext.Provider>
    </div>
  );
}

export default function DialogGallerySection() {
  return (
    <GallerySection
      title="Dialog"
      flips={[
        <DialogDemo key="session-settings" title="Session settings" />,
        <DialogDemo key="delete-session" title="Delete session" danger />,
        <DialogDemo key="custom-classes" title="Custom panel and body classes" customClasses />,
      ]}
    />
  );
}
