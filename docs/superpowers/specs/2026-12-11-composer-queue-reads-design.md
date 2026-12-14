# When the web composer reads its queue

A streamed reply changes what the reader sees. It says nothing about a pending send. The browser must update the reply without reading the local mutation database, including when the queue already contains a message.

## Approaches

Use the existing persistence notifications for durable changes. Narrow the thread observer to first acquisition and changes to the session or its queue/admission inputs. The UI can still observe the thread in memory. A timer would continue to read unchanged data and delay real updates. Removing the observer wholesale would risk missing an authoritative queue snapshot while the composer is unmounted.

An empty replay, one chunk, and ten chunks should each cause zero mutation database transactions once setup has settled. A real queue change still appears; receipts, recovery, cross-tab changes and reconnect keep their existing paths. This change has no cache migration, browser setting, new timer, protocol change, or claim about Safari CPU or typing. The live measurement is separate.
