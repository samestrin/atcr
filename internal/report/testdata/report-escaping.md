# atcr Review Report

Total findings: 1

| Severity | HIGH conf | MEDIUM conf | LOW conf |
|----------|-----------|-------------|----------|
| CRITICAL | 0 | 0 | 0 |
| HIGH | 1 | 0 | 0 |
| MEDIUM | 0 | 0 | 0 |
| LOW | 0 | 0 | 0 |

## Findings

### HIGH

- `bounds.go:12` — confidence HIGH, reviewers: greta
  - Problem: `` loop guard is i <= len(xs) & masks |x| > 0 with `code` and <b>markup</b> ``
  - Fix: `use i < len(xs)`
