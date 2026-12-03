- `atcr quickstart` binds mira to the next listed model instead of
  Synthetic's GLM-5.3, which can answer on the reasoning channel only and has
  no thinking-off switch, so mira truncated twice and contributed nothing; the
  default panel still runs GLM, Kimi and DeepSeek. Reconcile no longer pairs a
  reviewer's finding with another reviewer's finding about a different
  problem in the same function, which could show one defect's Problem with
  another's Fix and leave the real match as a solo finding. (issue 10463)
