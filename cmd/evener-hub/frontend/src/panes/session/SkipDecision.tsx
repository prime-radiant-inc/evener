import { createContext, useContext } from "react";
import { useOptionalNeedsYouController } from "../../shell/NeedsYouProvider";
import { Button } from "../../widgets";

// Only the main phone conversation can offer this shortcut. Switching
// sessions leaves the decision (including any draft) with its owner.
export const CanSkipDecision = createContext(false);

export function SkipDecision({ disabled }: { disabled: boolean }) {
  const canSkip = useContext(CanSkipDecision);
  const controller = useOptionalNeedsYouController();
  if (!canSkip || !controller) return null;
  return (
    <Button
      variant="quiet"
      size="md"
      disabled={disabled}
      data-skip-decision=""
      aria-description="Leave this decision open and switch to another waiting session"
      onKeyDown={(event) => {
        if (event.key === "Enter") event.stopPropagation();
      }}
      onClick={() => void controller.next()}
    >
      Skip for now
    </Button>
  );
}
