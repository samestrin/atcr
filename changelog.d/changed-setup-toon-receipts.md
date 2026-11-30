- `atcr init` (including `--refresh-personas`), `atcr quickstart`, `atcr skill`
  and `atcr skill export` now print one TOON receipt on stdout when stdout is
  not a terminal, when `ATCR_FORMAT=axi` is set, or when an agent marker
  (`CLAUDECODE`, `CODEX`, `OPENCODE`) is in the environment: the files written
  or skipped (`path`, `action`), `already_initialized` as a definitive state for
  `init`/`quickstart`, the destination and embedded version for `skill export`,
  and the next commands in `help[]` (quickstart's `export` key hint rides there
  too). An up-to-date persona refresh reports `count: 0` with a `help[]` line,
  never silence. `quickstart` in AXI mode never prompts, even with a terminal on
  stdin; its interactive wizard remains on the human path. `--human` and
  `ATCR_FORMAT=text` restore today's text unchanged. **Migration:** scripts that
  pipe these commands and parse their text output must add `--human` or set
  `ATCR_FORMAT=text`. (epic 165.2 T3)