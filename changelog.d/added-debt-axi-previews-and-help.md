- `atcr debt clean`, `debt filter` and `debt group` AXI output now cuts a
  `problem` or `fix` cell over 500 characters the way `atcr report` does,
  ending it with `(truncated: true, full size: N chars; --full prints it
  whole)`, and their new `--full` flag prints every cell whole. Those three and
  `debt validate` now end their AXI output with a `help[]` block of next steps;
  a `debt filter` whose `--max` cap hid matched items leads it with the same
  selection rerun under `--max 0`. (epic 165.1.1 T4)
