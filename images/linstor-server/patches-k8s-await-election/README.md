## Patches

### 001-fix-cve.patch

CVE fix

### 002-fix-cve.patch

CVE fix

Bump golang.org/x/net, golang.org/x/sys, golang.org/x/text and google.golang.org/protobuf to versions without known vulnerabilities.

### 003-fix-cve.patch

Bump golang.org/x/net to v0.60.0 (CVE-2026-78669) and golang.org/x/text to v0.42.0 (CVE-2026-56851).

### 004-fix-cve.patch

Raises `golang.org/x/net` v0.60.0 -> **v0.64.0** for **CVE-2026-97044** and
**CVE-2026-97047** (fixed in 0.64.0), **CVE-2026-78661** and **CVE-2026-97045**.
Applied after 003; `go.mod` / `go.sum` only.
