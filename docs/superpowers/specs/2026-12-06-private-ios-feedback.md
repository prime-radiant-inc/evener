# Private feedback from Evener for iPhone

**Proposal for discussion.** Give someone who just hit a problem one place to describe it, see exactly what will leave their phone, and get back to work.

## First version

Put **Send feedback** in Settings, reachable even when the hub is disconnected. Open an editable draft addressed to a dedicated, access-controlled Evener mailbox. Start the body with an empty writing area and end it with the app build and iOS version. Let the reporter choose the sending account. A description alone is enough. Screenshots and quoted text are explicit additions the reporter can inspect. Session identifiers, titles, transcripts, hostnames, paths and logs stay out of the default draft.

Use the native Mail composer when available. If Mail is unavailable, keep the written report on screen and let the reporter copy the text and destination for another mail app. Respect cancel, save draft and failure. Apple's sent result means Mail queued the message in its outbox. [Apple Mail composer](https://developer.apple.com/documentation/messageui/mfmailcomposeviewcontroller)

## Who reported it and what happens next

The private mailbox provides a reply address and a thread for follow-up. A triager can turn a report into a private engineering issue after reviewing what details should travel with it. Keep the reporter identity attached to the private intake record. Grant mailbox access only to the people doing triage. This also lets someone send feedback without a GitHub account or access to the code repository.

For a later trusted-reviewer workflow, record an explicitly verified reviewer identity and an allowlist at intake. A display name, typed address, device name or possession of a shared hub pairing is insufficient to authorize automatic action. If reliable identity is a launch requirement, prefer authenticated submission with a server-issued reviewer identity. Separate the authority to open a private triage item from the authority to change code or ship it. A report can propose work without granting either permission.

## Decisions before shipping

Choose the private recipient and an owner who will read and reply. Set the retention policy for reports and attachments. Decide whether replies plus manual triage are enough for the first release, or whether automating even initial triage justifies an authenticated service. GitHub can be the downstream engineering queue in either design.
