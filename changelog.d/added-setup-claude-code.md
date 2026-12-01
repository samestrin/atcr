- `atcr setup` installs the atcr skill and a session-start hook for Claude
  Code: the hook, merged into `.claude/settings.json`, runs `atcr --axi` so an
  agent session starts with the repository's review state. It writes the
  user-level files by default and the repository's with `--project`;
  `--dry-run` lists every file and writes nothing, a second run changes
  nothing, and `--uninstall` removes only what setup wrote (a settings file
  you had stays). A settings file that is not valid JSON or whose
  `hooks.SessionStart` is not a list, a symlinked agent dir, and running from
  the home directory are refused. (epic 165.1 T1)
