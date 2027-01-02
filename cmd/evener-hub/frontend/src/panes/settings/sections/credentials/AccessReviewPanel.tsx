import type { InstanceEntry } from "@evener/appwire-client";
import { Button, PropertyList } from "../../../../widgets";
import styles from "./ProviderConnection.module.css";
import { describeReviewChange, type PendingReview } from "./providerConnectionModel";

export interface AccessReviewPanelProps {
  review: PendingReview;
  unavailable: boolean;
  confirmationOwed: boolean;
  onUseReviewedAccess(target: InstanceEntry): void;
}

export function AccessReviewPanel({
  review,
  unavailable,
  confirmationOwed,
  onUseReviewedAccess,
}: AccessReviewPanelProps) {
  const reviewDiff = describeReviewChange(review);
  return (
    <div className={styles.review} data-testid="access-review">
      <p>Review changed access before contacting the provider.</p>
      {reviewDiff.hiddenEndpointChanged && (
        <p className={styles.note} data-review-detail="hidden-endpoint">
          The displayed URL stayed the same, while hidden endpoint details such as query parameters or request paths
          changed.
        </p>
      )}
      <PropertyList
        eyebrowLabels
        rows={[
          {
            label: "Was",
            mono: true,
            wrap: true,
            value: (
              <span data-destination="previous" className={styles.reviewValue}>
                <span>{review.previous?.baseUrl ?? "Not configured"}</span>
                {reviewDiff.details.map((detail) => (
                  <span key={detail.key} data-review-field={detail.key}>
                    {detail.label}: {detail.before}
                  </span>
                ))}
              </span>
            ),
          },
          {
            label: "Now",
            mono: true,
            wrap: true,
            value: (
              <span data-destination="current" className={styles.reviewValue}>
                <span>{review.current.baseUrl}</span>
                {reviewDiff.details.map((detail) => (
                  <span key={detail.key} data-review-field={detail.key}>
                    {detail.label}: {detail.after}
                  </span>
                ))}
              </span>
            ),
          },
        ]}
      />
      <Button disabled={unavailable || confirmationOwed} onClick={() => onUseReviewedAccess(review.current)}>
        Use reviewed access and test
      </Button>
    </div>
  );
}
