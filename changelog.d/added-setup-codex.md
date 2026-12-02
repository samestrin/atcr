- `atcr setup` now sets up Codex too (`--target codex`): a session-start hook
  running `atcr --axi` merged into `.codex/hooks.json`, `[features] hooks =
  true` added to `.codex/config.toml` (Codex runs no hooks without it), and the
  atcr skill under `.codex/skills/atcr/`. The config is edited line by line, so
  your other tables, keys and comments stay byte-for-byte; the lines setup adds
  end in `# added by atcr setup`, and `--uninstall` removes only those (a
  `hooks = true` you set yourself stays). A second run restores an entry you
  removed. A `config.toml` that is not valid TOML, or that sets `features`
  outside a `[features]` table, is refused and left untouched. (epic 165.1 T2)
