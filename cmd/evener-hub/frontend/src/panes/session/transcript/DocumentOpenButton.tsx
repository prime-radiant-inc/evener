import { useIsMobile } from "../../../shell/useIsMobile";
import { OpenButton, type OpenButtonProps } from "../../../widgets";

// A phone navigates to the document instead of adding a second column.
export function DocumentOpenButton({ path, onClick }: { path: string; onClick: OpenButtonProps["onClick"] }) {
  const mobile = useIsMobile();
  return <OpenButton label={`${mobile ? "Open file" : "Open beside"}: ${path}`} onClick={onClick} />;
}
