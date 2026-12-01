import { AttachmentPreviewUrlCache } from "./attachmentHydration";

// One object URL per staged attachment, shared by every pending row that
// renders it. The projection asks for a URL while it builds a row; the cache's
// subscriber drops a URL the moment its presentation id leaves the outbox,
// optimistic and recovery maps, so a delivered row's blob does not outlive it.
//
// It has its own module because the promotion that carries a served preview's
// bytes needs the same cache the projection served that preview from, and
// threads.ts cannot import the queue store that owns the projection (the queue
// store imports threads.ts).
export const attachmentPreviewUrls = new AttachmentPreviewUrlCache();
