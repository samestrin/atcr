- `atcr quickstart` no longer binds agents to Synthetic's GLM-5.3, which
  answers on the reasoning channel only and has no thinking-off switch, so an
  agent on it could truncate twice and contribute nothing; the agents go
  round-robin over the other listed models. Reconcile no longer pairs a
  reviewer's finding with another reviewer's finding about a different
  problem in the same function, which could show one defect's Problem with
  another's Fix and leave the real match as a solo finding. (issue 10463)
