import { IconButton, SendIcon } from "../../widgets";
import { GallerySection } from "../GallerySection";
import styles from "../gallery-section.module.css";

export default function SendIconGallerySection() {
  return (
    <GallerySection title="SendIcon" note="Send and Start share the same primary action.">
      <div className={styles.row}>
        <IconButton size="xs" data-compact-action="" label="Send" icon={<SendIcon />} />
        <IconButton size="xs" data-compact-action="" label="Start" icon={<SendIcon />} />
        <IconButton size="xs" data-compact-action="" label="Send" icon={<SendIcon />} disabled />
      </div>
    </GallerySection>
  );
}
