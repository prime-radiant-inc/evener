import { ContextCard } from "../../widgets/contextcard";
import { GallerySection } from "../GallerySection";
import styles from "./contextcard.module.css";

export default function ContextCardGallerySection() {
  return (
    <GallerySection title="ContextCard">
      <div className={styles.grid}>
        <ContextCard
          source="docs/web-ui/design-system.md"
          snippet="Align user text, agent prose, progress updates and collapsed step counts on one left edge. Show the agent mark once beside the opening byline."
          meta="1.2K chars"
          href="https://github.com/prime-radiant-inc/evener/blob/main/docs/web-ui/design-system.md"
        />
        <ContextCard
          source="src/widgets/card/index.tsx"
          snippet="A raised surface for grouping related content — its 1px ring comes from --shadow-card, not a border."
          meta="640 chars"
        />
        <ContextCard
          source="https://pkg.go.dev/context"
          snippet="Package context defines the Context type, which carries deadlines, cancellation signals, and other request-scoped values across API boundaries and between processes."
          href="https://pkg.go.dev/context"
        />
      </div>
    </GallerySection>
  );
}
