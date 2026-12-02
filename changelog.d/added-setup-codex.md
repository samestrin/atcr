- `atcr setup` now sets up Codex as well as Claude Code: a plain `atcr setup`
  installs both, and `--target claude` or `--target codex` narrows it to one.
  For Codex it merges a session-start hook running `atcr --axi` into
  `.codex/hooks.json`, adds `[features] hooks = true` to `.codex/config.toml`
  (Codex runs no hooks without it), and installs the atcr skill under
  `.codex/skills/atcr/`. The config is edited line by line, so your other
  tables, keys and comments stay byte-for-byte; the lines setup adds end in
  `# added by atcr setup`, and `--uninstall` removes only those (a
  `hooks = true` you set yourself stays). A second run restores an entry you
  removed. A `config.toml` that is not valid TOML, or that sets `features`
  outside a `[features]` table, is refused and left untouched; because every
  harness is planned before any file is written, that stops the whole run, and
  the error names the `--target` that sets up the others. (epic 165.1 T2)
