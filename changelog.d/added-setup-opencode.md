- `atcr setup` now sets up OpenCode too: a plugin at `.opencode/plugins/atcr.js`
  (`~/.config/opencode/plugins/atcr.js` at user level) adds the `atcr --axi`
  home view to each session's system context, and the atcr skill goes under
  `skills/atcr/` beside it. Setup owns the plugin file whole: a later run
  rewrites it, `--uninstall` removes it, and a file at that path that setup did
  not write is refused and left untouched. `--target opencode` sets up only
  OpenCode. (epic 165.1 T3)
