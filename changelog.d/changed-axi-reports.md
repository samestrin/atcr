- `history`, `scorecard`, `audit-report`, `quality-report` and `leaderboard`
  now print TOON on stdout when piped (or under `ATCR_FORMAT=axi` / an agent
  marker), with minimal default fields per row, `help[]` next steps and a
  definitive empty state (`count: 0` plus a help line on how to get data).
  `--human` and `ATCR_FORMAT=text` keep today's output unchanged, an explicit
  `--json` still wins, and `quality-report` renders TOON only when `--format`
  was not set — an explicit `--format md|json` wins. `leaderboard export`
  keeps its public submission JSON. Exit codes are unchanged. (epic 165.2 T4)