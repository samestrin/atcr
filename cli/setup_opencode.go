package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The OpenCode target of `atcr setup` (epic 165.1 T3): a plugin under the
// plugins dir that adds the AXI home view to the session's system context,
// and the atcr skill under skills/. It follows llm-data-axi's planOpenCode.
// OpenCode has no settings file to merge into: the plugin is setup's own
// file, so a repair is a rewrite and an uninstall a removal.

func init() { registerSetupTarget(openCodeSetupTarget{}) }

// openCodePluginMarker opens every plugin file setup writes. A file at the
// plugin's path without it is the user's own, and is never overwritten.
const openCodePluginMarker = "// Managed by `atcr setup`"

const openCodePluginRel = "plugins/atcr.js"

// openCodePluginTemplate is the plugin, with the two %s standing for the
// command and its arguments as JSON literals. Its shape is llm-data-axi's
// (after kunchenguid/axi packages/axi-sdk-js/src/hooks.ts): one default export
// that OpenCode 2 loads through id and setup(ctx), adding to the session's
// "context" hook, and OpenCode 1 through server(input), adding to
// experimental.chat.system.transform. Either way the home view goes into the
// system context once per session, and no tool is added. It runs the command
// without a shell. A failed run adds an error line naming the failure, not
// nothing: an empty context would read as a home view with nothing in it.
const openCodePluginTemplate = openCodePluginMarker + `; a later run rewrites this file.
// Adds the atcr home view (atcr --axi) to OpenCode's system context. No tool.
import { execFile } from "node:child_process";

const command = %s;
const args = %s;

function homeView(directory) {
  return new Promise((resolve) => {
    execFile(command, args, { cwd: directory || process.cwd(), timeout: 10000 }, (err, stdout, stderr) => {
      if (err) {
        const reason = String(stderr || stdout || err.message).trim() || err.message;
        resolve("error: atcr home view failed: " + reason);
        return;
      }
      resolve(String(stdout).trim());
    });
  });
}

function contextFor(directory) {
  const sessions = new Map();
  return async (sessionID) => {
    const key = sessionID ?? "";
    if (!sessions.has(key)) sessions.set(key, homeView(directory));
    return sessions.get(key);
  };
}

export default {
  id: "atcr",
  // OpenCode 2.
  async setup(ctx) {
    const context = contextFor(ctx.location.directory);
    await ctx.session.hook("context", async (event) => {
      const text = await context(event.sessionID);
      if (text) event.system.push({ type: "text", text });
    });
  },
  // OpenCode 1.
  async server({ directory }) {
    const context = contextFor(directory);
    return {
      "experimental.chat.system.transform": async (input, output) => {
        const text = await context(input.sessionID);
        if (text) output.system.push(text);
      },
    };
  },
};
`

// openCodePlugin is the plugin's whole content: setupHookCommand split into
// the program and its arguments, since the plugin runs it without a shell.
func openCodePlugin() []byte {
	fields := strings.Fields(setupHookCommand)
	command, _ := json.Marshal(fields[0]) // strings always marshal
	args, _ := json.Marshal(fields[1:])
	return []byte(fmt.Sprintf(openCodePluginTemplate, command, args))
}

type openCodeSetupTarget struct{}

func (openCodeSetupTarget) name() string { return "opencode" }

// openCodeUserDir is OpenCode's user-level config dir (not ~/.opencode), the
// parent of skillHarnesses' opencode user path.
const openCodeUserDir = "~/.config/opencode"

// agentDir is OpenCode's config dir: .opencode in a repository, and
// ~/.config/opencode for the user, under XDG_CONFIG_HOME instead when that is
// inside HOME (userHarnessRel).
func (t openCodeSetupTarget) agentDir(s setupScope) string {
	if s.project {
		return ".opencode"
	}
	rel, _ := userHarnessRel(s.root, t.name(), openCodeUserDir)
	return rel
}

// userWarning is userHarnessRel's warning for an XDG_CONFIG_HOME outside HOME.
func (t openCodeSetupTarget) userWarning(s setupScope) string {
	_, w := userHarnessRel(s.root, t.name(), openCodeUserDir)
	return w
}

// plan writes the plugin whole: a marked plugin whose bytes differ is
// replaced. A file without the marker is refused and left as it is.
func (t openCodeSetupTarget) plan(env *setupEnv) ([]setupChange, error) {
	rel := filepath.FromSlash(openCodePluginRel)
	existing, err := env.read(rel)
	if err != nil {
		return nil, err
	}
	if existing != nil && !bytes.HasPrefix(existing, []byte(openCodePluginMarker)) {
		return nil, fmt.Errorf("%s was not written by atcr setup; refusing to overwrite it; move it aside and run setup again", env.path(rel))
	}
	skill, err := setupSkillWrites(setupSkillRel(t.name(), t.agentDir(env.scope), env.scope))
	if err != nil {
		return nil, err
	}
	return append([]setupChange{{rel: rel, content: openCodePlugin()}}, skill...), nil
}

// uninstall removes the plugin when it carries the marker; a file without it
// is the user's, and is kept and listed as kept. The plugins dir goes only if
// setup created it and nothing else is in it.
func (t openCodeSetupTarget) uninstall(env *setupEnv) ([]setupChange, error) {
	var out []setupChange
	rel := filepath.FromSlash(openCodePluginRel)
	existing, err := env.read(rel)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		// The manifest has no hash for a plugin, so an owned removal is a keep.
		marked := bytes.HasPrefix(existing, []byte(openCodePluginMarker))
		out = append(out, setupChange{rel: rel, remove: true, owned: !marked})
	}
	skill, err := setupSkillRemovals(setupSkillRel(t.name(), t.agentDir(env.scope), env.scope))
	if err != nil {
		return nil, err
	}
	return append(out, skill...), nil
}

// openCodeDefaultTarget is the OpenCode target at ~/.config/opencode whatever
// XDG_CONFIG_HOME says: where a setup run before XDG_CONFIG_HOME was set
// installed. Only an uninstall plans it. The rest is openCodeSetupTarget's: the
// plugin and the skill sit at the same place inside either dir.
type openCodeDefaultTarget struct{ openCodeSetupTarget }

func (openCodeDefaultTarget) agentDir(setupScope) string {
	return filepath.FromSlash(strings.TrimPrefix(openCodeUserDir, "~/"))
}

// formerTarget is openCodeDefaultTarget when a user-level uninstall must look
// there too: XDG_CONFIG_HOME moved the agent dir, and the default dir is
// another directory that holds something at a path setup writes. Without that
// check a ~/.config linked elsewhere, which setup refuses, would stop the
// uninstall though atcr was never installed behind it.
func (t openCodeSetupTarget) formerTarget(s setupScope) setupTarget {
	former := openCodeDefaultTarget{}
	dir, def := filepath.Join(s.root, t.agentDir(s)), filepath.Join(s.root, former.agentDir(s))
	if s.project || dir == def {
		return nil
	}
	if a, err := os.Stat(dir); err == nil {
		if b, err := os.Stat(def); err == nil && os.SameFile(a, b) {
			return nil
		}
	}
	for _, rel := range []string{setupManifestName, openCodePluginRel, setupSkillRel(t.name(), t.agentDir(s), s)} {
		if _, err := os.Stat(filepath.Join(def, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
			return former
		}
	}
	return nil
}

// setupMover is a target whose user-level dir may have moved since an earlier
// setup run. formerTarget is the target at the former dir, or nil when there
// is nothing to look at there.
type setupMover interface {
	formerTarget(s setupScope) setupTarget
}

// planSetupTargetDirs is planSetupTarget, plus on uninstall the target's former
// dir. Each dir is planned under its own manifest and the same guards, and both
// before anything is removed, so a refusal at either changes neither.
func planSetupTargetDirs(t setupTarget, scope setupScope, uninstall bool) ([]plannedSetupChange, error) {
	changes, err := planSetupTarget(t, scope, uninstall)
	m, ok := t.(setupMover)
	if err != nil || !uninstall || !ok {
		return changes, err
	}
	former := m.formerTarget(scope)
	if former == nil {
		return changes, nil
	}
	more, err := planSetupTarget(former, scope, uninstall)
	return append(changes, more...), err
}
