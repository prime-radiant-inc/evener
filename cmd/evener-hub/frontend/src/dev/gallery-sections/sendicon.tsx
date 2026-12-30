import { IconButton, SendIcon, Tooltip } from "../../widgets";
import { GallerySection } from "../GallerySection";
import styles from "../gallery-section.module.css";

export default function SendIconGallerySection() {
  return (
    <GallerySection title="SendIcon" note="Send and Start share the same primary action.">
      <div className={styles.row}>
        <Tooltip label="Send now">
          <IconButton size="xs" data-compact-action="" label="Send" icon={<SendIcon />} />
        </Tooltip>
        <Tooltip label="Start session">
          <IconButton size="xs" data-compact-action="" label="Start" icon={<SendIcon />} />
        </Tooltip>
        <IconButton size="xs" data-compact-action="" label="Send" icon={<SendIcon />} disabled />
      </div>
    </GallerySection>
  );
}
