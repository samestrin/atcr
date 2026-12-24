# Grounding check spike results

**Verdict: NOT MEASURABLE.** At the recorded threshold of **0.5**, the four measurable adoption-gate conditions fail. The human-authored absence condition is not measurable because only 4 of the 10 items required by AC4 are available, so the overall verdict is not measurable and no pass is claimed. The measurements below are the record; no optional-sidecar follow-up epic is proposed.

All runs used `lettucedetect` 0.2.3 with `KRLabsOrg/lettucedect-v2-mmbert-base` at revision `e4b105921ef7e58340279ebd0b4d24af428ca197`. An item is marked when at least one predicted span has confidence at or above the threshold. Percentages below are rounded to two decimal places.

## Marking results

The full-set counts come from [`results/2026-12-24-gpu-full.json`](results/2026-12-24-gpu-full.json).

| Subset | Marked / total | Marked |
|---|---:|---:|
| Known true, all | 34 / 161 | 21.12% |
| Known true, AI-retained | 32 / 128 | 25.00% |
| Known true, human-authored | 2 / 33 | 6.06% |
| Known true, absence claims | 12 / 42 | 28.57% |
| Known true, human-authored absence claims | 0 / 4 | 0.00% |
| Known false, all | 35 / 123 | 28.46% |
| Known false, AI-retained | 31 / 96 | 32.29% |
| Known false, human-authored | 4 / 27 | 14.81% |

The 50 real findings are hand-labelled in [`real50.json`](real50.json). Their counts come from [`results/2026-12-24-gpu-real50.json`](results/2026-12-24-gpu-real50.json); the CPU run recorded the same counts.

| Operator label | Marked / total | Marked |
|---|---:|---:|
| Supported | 2 / 24 | 8.33% |
| Content not supported | 0 / 14 | 0.00% |
| Absence claim | 0 / 12 | 0.00% |

## Seconds per finding

These timings exclude model loading, which is reported separately. The GPU was an NVIDIA GeForce GTX 1080 Ti using fp32; the CPU run used 8 threads.

| Input | Device | Findings | p50 seconds / finding | p95 seconds / finding | Model load seconds | Source |
|---|---|---:|---:|---:|---:|---|
| Full set | GPU | 284 | 0.039288 | 0.107062 | 6.302612 | [`gpu-full`](results/2026-12-24-gpu-full.json) |
| Real 50 | GPU | 50 | 0.068151 | 0.101790 | 6.435191 | [`gpu-real50`](results/2026-12-24-gpu-real50.json) |
| Real 50 | CPU | 50 | 0.562229 | 0.825324 | 6.662293 | [`cpu-real50`](results/2026-12-24-cpu-real50.json) |

## Neighbour checks

The GPU runs recorded one baseline and one during-run sample. The configured GPU memory fraction was 0.25. In the table, errors are neighbour-service error responses and health failures are unsuccessful checks of the other GPU process; both columns show baseline / during. Memory is aggregate MiB, with total GPU memory shown as baseline → during.

| Input | Neighbour p50 ms, baseline → during | During / baseline | Errors | Health failures | Spike peak reserved / cap MiB | Total MiB, baseline → during | Result |
|---|---:|---:|---:|---:|---:|---:|---|
| Full set | 0.232 → 0.406 | 1.75× | 0 / 0 | 0 / 0 | 1,312.0 / 2,789.4 | 2,033 → 3,449 | **Fail:** latency exceeds 1.2× baseline |
| Real 50 | 0.263 → 0.269 | 1.0228× | 0 / 0 | 0 / 0 | 1,294.0 / 2,789.4 | 2,033 → 3,451 | **Pass** |

Sources: [`gpu-full`](results/2026-12-24-gpu-full.json) and [`gpu-real50`](results/2026-12-24-gpu-real50.json). Both spike processes stayed below the configured memory cap, and both neighbour checks had zero errors and health failures. The full-set run nevertheless fails the neighbour-latency criterion; the real-50 run stays within it. CPU neighbour probes were not applicable.

## Adoption-gate decision

| Condition | Required | Measured | Result |
|---|---:|---:|---|
| Known-false items marked | At least 40% | 28.46% (35 / 123) | **Fail** |
| Known-true human-authored items marked | At most 5% | 6.06% (2 / 33) | **Fail** |
| Known-true human-authored absence items marked | At most 10% | 0.00% (0 / 4) | **Not measurable (4 of the 10 items needed)** |
| Real findings labelled “content not supported” marked | At least 30% | 0.00% (0 / 14) | **Fail** |
| Real findings labelled “supported” marked | At most 5% | 8.33% (2 / 24) | **Fail** |

No adoption-gate condition passes: the four measurable conditions fail, and the human-authored absence condition is not measurable with 4 of the 10 items needed (raw result 0 / 4). The real-finding absence class is reported above but is not gated. Under AC4 the overall verdict is not measurable; the spike closes without a sidecar plan or changes to review behavior.
