import type { ReactNode } from "react";
import { PanelControls } from "../../shell/PanelControls";
import type { ActivityScope } from "../../shell/statusbar/statusScope";
import { useIsMobile } from "../../shell/useIsMobile";
import { requireClass } from "../../widgets/internal/requireClass";
import { DesktopOverviewButton } from "../session/chrome/SessionInspectionActions";
import { ScopeActivityControls, ScopeRuntimeState } from "./ActivityPeek";
import { returnFromAgentCascade } from "./actions";
import styles from "./zoom.module.css";

const CLASS = {
  header: requireClass(styles.header, "zoom.module.css", "header"),
  heading: requireClass(styles.heading, "zoom.module.css", "heading"),
  title: requireClass(styles.title, "zoom.module.css", "title"),
  content: requireClass(styles.content, "zoom.module.css", "content"),
  columnFooterBar: requireClass(styles.columnFooterBar, "zoom.module.css", "columnFooterBar"),
  columnComposerBar: requireClass(styles.columnComposerBar, "zoom.module.css", "columnComposerBar"),
};

// The column frame around an embedded conversation: the cascade's own chrome
// (title, runtime state, activity controls) plus the conversation's footer
// in the column's bottom bar. The conversation itself renders into `content`
// through the shared ConversationBody; the old Open-conversation link is gone
// because there is no other view to open.
export function CascadeColumn({
  paneId,
  scope,
  selected,
  siblings,
  content,
  conversationFooter,
}: {
  paneId: string;
  scope: ActivityScope;
  selected: boolean;
  siblings?: ReactNode;
  content: ReactNode;
  conversationFooter: ReactNode;
}) {
  const mobile = useIsMobile();
  return (
    <>
      {/* The phone's top bar already publishes the selected conversation's
       * name, so the column's own title stays desktop-only. Any desktop column
       * whose ref is not the selected ref served by the pane-wide StatusBar
       * below keeps compact activity peeks in its header so it can be
       * inspected independently without adding a second strip above StatusBar. */}
      {!mobile && (
        <header className={CLASS.header}>
          <div className={CLASS.heading}>
            <h3 className={CLASS.title} title={scope.leaf.title}>
              {scope.leaf.title}
            </h3>
            <ScopeRuntimeState scope={scope} />
          </div>
          {siblings}
          <div className={styles.soloActions}>
            <PanelControls
              paneId={paneId}
              closeLabel="Close agent view"
              onClose={() => returnFromAgentCascade(paneId)}
            />
          </div>
          {selected && (
            <DesktopOverviewButton sessionRef={scope.leaf.ref} paneId={paneId} ownerName={scope.leaf.title} />
          )}
          {!selected && <ScopeActivityControls paneId={paneId} scope={scope} compact />}
        </header>
      )}
      {mobile && siblings && <div className={styles.mobileSiblings}>{siblings}</div>}
      <div className={CLASS.content} data-testid="cascade-column-content">
        {content}
      </div>
      {mobile && (
        <div className={CLASS.columnFooterBar} data-testid="cascade-column-footer">
          <ScopeRuntimeState scope={scope} />
          {conversationFooter}
        </div>
      )}
      {!mobile && conversationFooter && <div className={CLASS.columnComposerBar}>{conversationFooter}</div>}
      {/* Mobile omits the pane-wide StatusBar, so the column's own activity
       * controls stay as its single bottom activity strip. */}
      {mobile && <ScopeActivityControls paneId={paneId} scope={scope} compact />}
    </>
  );
}
