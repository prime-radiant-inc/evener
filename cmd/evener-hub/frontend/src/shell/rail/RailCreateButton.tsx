import { IconButton } from "../../widgets";
import { PlusIcon } from "./railIcons";
import { useIPhoneCreateButton } from "./useIPhoneCreateButton";

export function RailCreateButton({ onCreate }: { onCreate: () => void }) {
  const createButton = useIPhoneCreateButton();

  return (
    <IconButton
      variant="primary"
      size="md"
      data-testid="rail-new-session"
      ref={createButton.ref}
      aria-hidden={createButton.shown || undefined}
      tabIndex={createButton.shown ? -1 : undefined}
      style={createButton.shown ? { opacity: 0 } : undefined}
      label="New session"
      icon={<PlusIcon />}
      onClick={onCreate}
    />
  );
}
