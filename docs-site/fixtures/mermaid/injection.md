# Injection fixture

A label carrying forbidden markup alongside visible text.

```mermaid
flowchart TD
  A["<a href='https://example.com/'>anchor</a><img src='data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw==' onerror='alert(1)'>visible"] --> B[target]
```
