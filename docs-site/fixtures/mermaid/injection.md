# Injection fixture

A label carrying forbidden markup alongside visible text.

```mermaid
flowchart TD
  A["<a href='https://example.com/'>anchor</a><img src='http://127.0.0.1:4175/mermaid-exfiltration.png' onerror='alert(1)'>visible"] --> B[target]
```
