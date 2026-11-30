- `atcr config set`, `atcr config reset-install-id`, `atcr doctor`, `atcr models`
  (the bare listing, `check` and `refresh`) and `atcr trust` now print one
  token-dense TOON result document on stdout when stdout is not a terminal (a
  pipe or redirect) or an agent is detected, with `help[]` next steps and a
  definitive empty state. `doctor` reports one row per endpoint (`name`,
  `status`, `latency_ms`); a failing endpoint's `help[]` points at
  `atcr doctor --human`. `--human`, a terminal, and an explicit `--json` (where
  the command has it) keep today's output, and exit codes are unchanged.
  (epic 165.2 T2)
