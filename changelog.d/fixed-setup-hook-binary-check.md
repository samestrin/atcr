- `atcr setup` now checks that the `atcr` its session hooks run (the bare
  `atcr --axi`, found on `PATH`) is the executable that ran setup. The receipt
  reports `hook_atcr` and `hook_check: ok|mismatch|missing|unknown` (`unknown`
  when setup cannot resolve its own executable); a mismatch adds
  `setup_exec` and leads `help[]` with the `export PATH=…` that puts it first,
  and the human output warns on stderr. Closes AXI audit Exception 15. (epic
  165.1.1 AC5)
