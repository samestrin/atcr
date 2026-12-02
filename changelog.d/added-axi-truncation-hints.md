- `atcr report` AXI output now says when it cut something. A findings cell
  over 500 characters ends with `(truncated: true, full size: N chars; --full
  prints it whole)`, and the new `--full` flag prints every cell whole. A
  report capped by `ATCR_AXI_MAX_LINES` leads its `help[]` with the command
  that returns the remaining rows. (epic 165.1.1 T3)
