package cli

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// The Claude Code target of `atcr setup` (epic 165.1 T1): a SessionStart hook
// merged into .claude/settings.json and the atcr skill under .claude/skills/.
// It follows llm-data-axi's planClaude, planSettings and repairSessionStart.

func init() { registerSetupTarget(claudeSetupTarget{}) }

// claudeHookTemplate is the SessionStart hook group setup appends: one
// command hook running setupHookCommand, with no matcher, so it fires on
// every session start (startup, resume, clear and compact).
//
//go:embed setup_claude_hook.json
var claudeHookTemplate []byte

const claudeSettingsRel = "settings.json"

type claudeSetupTarget struct{}

func (claudeSetupTarget) name() string { return "claude" }

func (claudeSetupTarget) agentDir(setupScope) string { return ".claude" }

func (t claudeSetupTarget) plan(env *setupEnv) ([]setupChange, error) {
	raw, err := env.read(claudeSettingsRel)
	if err != nil {
		return nil, err
	}
	settings, err := mergeSessionStartHook(env.path(claudeSettingsRel), raw)
	if err != nil {
		return nil, err
	}
	skill, err := setupSkillWrites(setupSkillRel(t.name(), t.agentDir(env.scope), env.scope))
	if err != nil {
		return nil, err
	}
	return append([]setupChange{{rel: claudeSettingsRel, content: settings}}, skill...), nil
}

// uninstall takes setup's hook entry out of settings.json. A settings file
// setup created is removed once nothing but an empty object is left; one the
// user had, or added to, stays with their content.
func (t claudeSetupTarget) uninstall(env *setupEnv) ([]setupChange, error) {
	var out []setupChange
	raw, err := env.read(claudeSettingsRel)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		settings, found, err := removeSessionStartHook(env.path(claudeSettingsRel), raw)
		if err != nil {
			return nil, err
		}
		switch {
		case !found:
		case env.created(claudeSettingsRel) && bytes.Equal(settings, []byte("{}\n")):
			out = append(out, setupChange{rel: claudeSettingsRel, remove: true})
		default:
			out = append(out, setupChange{rel: claudeSettingsRel, content: settings})
		}
	}
	skill, err := setupSkillRemovals(setupSkillRel(t.name(), t.agentDir(env.scope), env.scope))
	if err != nil {
		return nil, err
	}
	return append(out, skill...), nil
}

// sessionStartGroups parses a settings file (Claude Code's settings.json or
// any file of its shape) down to hooks.SessionStart. raw is nil when the file
// does not exist. A file that is not a JSON object, a "hooks" that is not an
// object, or a "hooks.SessionStart" that is not a list is refused: setup
// cannot merge into it without guessing, and the file is left untouched.
func sessionStartGroups(path string, raw []byte) (root, hooks jsonObject, groups []json.RawMessage, err error) {
	if raw != nil {
		if root, err = parseJSONObject(raw); err != nil {
			return root, hooks, nil, fmt.Errorf("%s: %w; refusing to overwrite it", path, err)
		}
	}
	if v, ok := root.get("hooks"); ok {
		if hooks, err = parseJSONObject(v); err != nil {
			return root, hooks, nil, fmt.Errorf(`%s: "hooks": %w; refusing to overwrite it`, path, err)
		}
	}
	if v, ok := hooks.get("SessionStart"); ok {
		if err := json.Unmarshal(v, &groups); err != nil || groups == nil {
			return root, hooks, nil, fmt.Errorf(`%s: "hooks.SessionStart" is not a list; refusing to overwrite it`, path)
		}
	}
	return root, hooks, groups, nil
}

// mergeSessionStartHook returns the settings with exactly one setup hook in
// hooks.SessionStart. When that already holds, raw comes back unchanged, so
// the file is left byte-for-byte alone. Otherwise later duplicates of the
// hook are dropped, or the hook group is appended, and the file is laid out
// with two-space indents; key order and every other value are kept as read.
func mergeSessionStartHook(path string, raw []byte) ([]byte, error) {
	root, hooks, groups, err := sessionStartGroups(path, raw)
	if err != nil {
		return nil, err
	}
	groups, found, changed := filterSessionStartHook(groups, true)
	if found && !changed {
		return raw, nil
	}
	if !found {
		var group bytes.Buffer
		if err := json.Compact(&group, claudeHookTemplate); err != nil {
			return nil, fmt.Errorf("embedded hook template: %w", err)
		}
		groups = append(groups, group.Bytes())
	}
	list, _ := json.Marshal(groups) // a slice of valid raw messages always marshals
	hooks.set("SessionStart", list)
	root.set("hooks", hooks.encode())
	return indentJSON(root.encode())
}

// removeSessionStartHook returns the settings with every setup hook taken out
// of hooks.SessionStart. A SessionStart list, and then a hooks object, left
// empty is dropped too. found is false when there was no setup hook; raw then
// comes back unchanged.
func removeSessionStartHook(path string, raw []byte) (out []byte, found bool, err error) {
	root, hooks, groups, err := sessionStartGroups(path, raw)
	if err != nil {
		return nil, false, err
	}
	groups, found, _ = filterSessionStartHook(groups, false)
	if !found {
		return raw, false, nil
	}
	if len(groups) == 0 {
		hooks.del("SessionStart")
	} else {
		list, _ := json.Marshal(groups)
		hooks.set("SessionStart", list)
	}
	if len(hooks.keys) == 0 {
		root.del("hooks")
	} else {
		root.set("hooks", hooks.encode())
	}
	out, err = indentJSON(root.encode())
	return out, true, err
}

// filterSessionStartHook walks the SessionStart groups for setup hook entries
// (command exactly setupHookCommand). With keepFirst the first one stays and
// every later one is removed; without it all are removed. A group the removal
// empties is dropped. found reports whether any setup hook was there;
// changed whether the groups differ from the input. Every other entry and
// group is kept as read, including ones that are not shaped as expected.
func filterSessionStartHook(groups []json.RawMessage, keepFirst bool) (out []json.RawMessage, found, changed bool) {
	for _, g := range groups {
		group, err := parseJSONObject(g)
		if err != nil {
			out = append(out, g)
			continue
		}
		v, _ := group.get("hooks")
		var entries []json.RawMessage
		if json.Unmarshal(v, &entries) != nil {
			out = append(out, g)
			continue
		}
		var kept []json.RawMessage
		groupChanged := false
		for _, e := range entries {
			var entry struct {
				Command *string `json:"command"`
			}
			if json.Unmarshal(e, &entry) != nil || entry.Command == nil || *entry.Command != setupHookCommand {
				kept = append(kept, e)
				continue
			}
			if keepFirst && !found {
				kept = append(kept, e)
			} else {
				groupChanged = true
			}
			found = true
		}
		if !groupChanged {
			out = append(out, g)
			continue
		}
		changed = true
		if len(kept) == 0 {
			continue
		}
		list, _ := json.Marshal(kept)
		group.set("hooks", list)
		out = append(out, group.encode())
	}
	return out, found, changed
}

func indentJSON(compact []byte) ([]byte, error) {
	var out bytes.Buffer
	if err := json.Indent(&out, compact, "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

// jsonObject is a JSON object that keeps its key order. encoding/json sorts
// map keys, which would reorder a user's settings file on every merge.
type jsonObject struct {
	keys []string
	vals map[string]json.RawMessage
}

func parseJSONObject(raw []byte) (jsonObject, error) {
	obj := jsonObject{vals: map[string]json.RawMessage{}}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return obj, errors.New("not valid JSON")
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return obj, errors.New("not a JSON object")
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return obj, fmt.Errorf("invalid JSON: %w", err)
		}
		key := tok.(string) // inside an object the decoder yields only string keys
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return obj, fmt.Errorf("invalid JSON: %w", err)
		}
		obj.set(key, v)
	}
	if _, err := dec.Token(); err != nil {
		return obj, fmt.Errorf("invalid JSON: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return obj, errors.New("trailing data after the JSON object")
	}
	return obj, nil
}

func (o jsonObject) get(key string) (json.RawMessage, bool) {
	v, ok := o.vals[key]
	return v, ok
}

func (o *jsonObject) set(key string, v json.RawMessage) {
	if o.vals == nil {
		o.vals = map[string]json.RawMessage{}
	}
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = v
}

func (o *jsonObject) del(key string) {
	if _, ok := o.vals[key]; !ok {
		return
	}
	delete(o.vals, key)
	for i, k := range o.keys {
		if k == key {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			return
		}
	}
}

// encode writes the object compactly; indentJSON lays it out afterwards.
// Keys are re-marshalled without HTML escaping; values are copied verbatim.
func (o jsonObject) encode() json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(k)
		b.Truncate(b.Len() - 1) // Encode appends a newline
		b.WriteByte(':')
		b.Write(o.vals[k])
	}
	b.WriteByte('}')
	return b.Bytes()
}
