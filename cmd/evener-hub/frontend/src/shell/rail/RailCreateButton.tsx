import { type RefObject, useCallback, useMemo, useRef } from "react";
import { IconButton } from "../../widgets";
import { PlusIcon } from "./railIcons";
import { useIPhoneCreateButton } from "./useIPhoneCreateButton";

export function RailCreateButton({
  containerRef,
  onCreate,
}: {
  containerRef: RefObject<HTMLDivElement | null>;
  onCreate: () => void;
}) {
  const buttonNodeRef = useRef<HTMLButtonElement | null>(null);
  // Ancestor refs attach after child layout effects run on mount; fall back to
  // the live DOM container so initial native frame measurement still arms.
  const resolvedContainerRef = useMemo<RefObject<HTMLDivElement | null>>(
    () => ({
      get current() {
        return (
          containerRef.current ??
          buttonNodeRef.current?.closest<HTMLDivElement>("[data-sidebar-rail]") ??
          (buttonNodeRef.current?.parentElement as HTMLDivElement | null) ??
          null
        );
      },
    }),
    [containerRef],
  );
  const createButton = useIPhoneCreateButton(resolvedContainerRef);
  const setButtonRef = useCallback(
    (node: HTMLButtonElement | null) => {
      buttonNodeRef.current = node;
      createButton.ref.current = node;
    },
    [createButton.ref],
  );

  return (
    <IconButton
      variant="primary"
      size="md"
      data-testid="rail-new-session"
      ref={setButtonRef}
      aria-hidden={createButton.shown || undefined}
      tabIndex={createButton.shown ? -1 : undefined}
      style={createButton.shown ? { opacity: 0 } : undefined}
      label="New session"
      icon={<PlusIcon />}
      onClick={onCreate}
    />
  );
}
