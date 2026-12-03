- `atcr quickstart` binds mira to the next listed model instead of
  Synthetic's GLM-5.3, which can answer on the reasoning channel only and has
  no thinking-off switch, so mira truncated twice and contributed nothing; the
  default panel still runs GLM, Kimi and DeepSeek. Each GLM agent it writes
  also gets a `<persona>-fallback` agent on the next non-GLM model, and a
  200-second call timeout so that backup still has time to serve the slot,
  because GLM-5.3 can truncate on any agent. Reconcile no longer pairs a
  reviewer's finding with another reviewer's finding about a different
  problem in the same function, which could show one defect's Problem with
  another's Fix and leave the real match as a solo finding. A merged finding
  now takes its Problem and Fix from the same reviewer's finding instead of
  the longest of each, which could still mix two defects. (issue 10463)
