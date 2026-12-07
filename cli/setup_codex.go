package cli

import (
	"bytes"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// The Codex target of `atcr setup` (epic 165.1 T2): a SessionStart hook
// merged into .codex/hooks.json, which has the shape of Claude Code's
// settings and is merged the same way, plus [features] hooks = true in
// .codex/config.toml, without which Codex does not run hooks.json, and the
// atcr skill under .codex/skills/. It follows llm-data-axi's planCodex and
// planCodexConfig.

func init() { registerSetupTarget(codexSetupTarget{}) }

const (
	codexHooksRel  = "hooks.json"
	codexConfigRel = "config.toml"

	// codexFlagMarker ends every config.toml line setup writes: the
	// hooks = true key and, when setup added the table, its [features]
	// header. --uninstall removes only marked lines, so a flag the user set
	// themselves stays.
	codexFlagMarker = "# added by atcr setup"
	codexFlagLine   = "hooks = true " + codexFlagMarker
)

type codexSetupTarget struct{}

func (codexSetupTarget) name() string { return "codex" }

func (codexSetupTarget) agentDir(setupScope) string { return ".codex" }

func (t codexSetupTarget) plan(env *setupEnv) ([]setupChange, error) {
	raw, err := env.read(codexHooksRel)
	if err != nil {
		return nil, err
	}
	rawConfig, err := env.read(codexConfigRel)
	if err != nil {
		return nil, err
	}
	hooks, err := mergeSessionStartHook(env.path(codexHooksRel), raw)
	if err != nil {
		return nil, err
	}
	config, err := addCodexHooksFlag(env.path(codexConfigRel), rawConfig)
	if err != nil {
		return nil, err
	}
	skill, err := setupSkillWrites(setupSkillRel(t.name(), t.agentDir(env.scope), env.scope))
	if err != nil {
		return nil, err
	}
	return append([]setupChange{
		{rel: codexHooksRel, content: hooks},
		{rel: codexConfigRel, content: config},
	}, skill...), nil
}

// uninstall takes setup's hook entry out of hooks.json and setup's marked
// lines out of config.toml. Either file is removed when setup created it and
// nothing of the user's is left in it; otherwise it stays with their content.
func (t codexSetupTarget) uninstall(env *setupEnv) ([]setupChange, error) {
	var out []setupChange
	raw, err := env.read(codexHooksRel)
	if err != nil {
		return nil, err
	}
	rawConfig, err := env.read(codexConfigRel)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		hooks, found, err := removeSessionStartHook(env.path(codexHooksRel), raw)
		if err != nil {
			return nil, err
		}
		switch {
		case !found:
		case env.created(codexHooksRel) && bytes.Equal(hooks, []byte("{}\n")):
			out = append(out, setupChange{rel: codexHooksRel, remove: true})
		default:
			out = append(out, setupChange{rel: codexHooksRel, content: hooks})
		}
	}
	if rawConfig != nil {
		config, found, err := removeCodexHooksFlag(env.path(codexConfigRel), rawConfig)
		if err != nil {
			return nil, err
		}
		switch {
		case !found:
		case env.created(codexConfigRel) && strings.TrimSpace(string(config)) == "":
			out = append(out, setupChange{rel: codexConfigRel, remove: true})
		default:
			out = append(out, setupChange{rel: codexConfigRel, content: config})
		}
	}
	skill, err := setupSkillRemovals(setupSkillRel(t.name(), t.agentDir(env.scope), env.scope))
	if err != nil {
		return nil, err
	}
	return append(out, skill...), nil
}

var (
	tomlTableHeaderRE = regexp.MustCompile(`^\s*\[`)
	tomlFeaturesRE    = regexp.MustCompile(`^\s*\[\s*features\s*\]\s*(#.*)?$`)
	tomlHooksKeyRE    = regexp.MustCompile(`^(\s*)hooks\s*=`)
	codexFlagLineRE   = regexp.MustCompile(`^\s*hooks\s*=\s*true\s*` + regexp.QuoteMeta(codexFlagMarker) + `\s*$`)
	codexFeaturesRE   = regexp.MustCompile(`^\s*\[\s*features\s*\]\s*` + regexp.QuoteMeta(codexFlagMarker) + `\s*$`)
)

// decodeCodexConfig decodes config.toml; raw is nil when it does not exist.
// A file that is not valid TOML is refused, so setup never edits a config it
// cannot read.
func decodeCodexConfig(path string, raw []byte) (map[string]any, error) {
	out := map[string]any{}
	if _, err := toml.Decode(string(raw), &out); err != nil {
		return nil, fmt.Errorf("%s is not valid TOML: %w; refusing to overwrite it", path, err)
	}
	return out, nil
}

// codexFeaturesTable finds the [features] header among lines and the lines
// of its table: from the line after the header up to the next table header,
// skipping brackets inside multi-line arrays and strings. header is -1 when
// the file has no [features] header.
func codexFeaturesTable(lines []string) (header, end int) {
	header = slices.IndexFunc(lines, func(l string) bool {
		return tomlFeaturesRE.MatchString(strings.TrimRight(l, "\r\n"))
	})
	if header < 0 {
		return -1, -1
	}
	depth, multiline := 0, ""
	for j := header + 1; j < len(lines); j++ {
		if depth == 0 && multiline == "" && tomlTableHeaderRE.MatchString(lines[j]) {
			return header, j
		}
		depth, multiline = tomlBracketDepth(lines[j], depth, multiline)
	}
	return header, len(lines)
}

// codexTopLevelLines reports, for each line of the table body lines[from:to],
// whether it starts outside any multi-line array, inline table or string, so
// a "hooks =" inside a string or array is not read as the key.
func codexTopLevelLines(lines []string, from, to int) []bool {
	out := make([]bool, to-from)
	depth, multiline := 0, ""
	for j := from; j < to; j++ {
		out[j-from] = depth == 0 && multiline == ""
		depth, multiline = tomlBracketDepth(lines[j], depth, multiline)
	}
	return out
}

// addCodexHooksFlag returns config.toml with features.hooks = true. A config
// that already has it comes back byte-for-byte unchanged. Otherwise it edits
// lines rather than re-encoding, so comments, key order and formatting
// survive: an existing hooks key in [features] has its whole line replaced
// (its indentation and line ending kept, any trailing comment not), a
// [features] table without one gets the key under its header, and a file
// with no features at all gets the table appended (features set any other
// way, as dotted keys, an inline table or only [features.x] subtables, is
// refused). Every line setup writes carries codexFlagMarker. The result is
// decoded and refused unless the only change is features.hooks: that check,
// not the line scanner, is what keeps a misread file (a "[features]" line
// inside another table's multi-line string, say) from being rewritten.
func addCodexHooksFlag(path string, raw []byte) ([]byte, error) {
	before, err := decodeCodexConfig(path, raw)
	if err != nil {
		return nil, err
	}
	if fm, ok := before["features"].(map[string]any); ok && fm["hooks"] == true {
		return raw, nil
	}

	lines := strings.SplitAfter(string(raw), "\n")
	header, end := codexFeaturesTable(lines)
	_, hasFeatures := before["features"]
	var out string
	switch {
	case header >= 0:
		eol := "\n"
		if strings.HasSuffix(lines[header], "\r\n") {
			eol = "\r\n"
		}
		key := -1
		for i, top := range codexTopLevelLines(lines, header+1, end) {
			if top && tomlHooksKeyRE.MatchString(lines[header+1+i]) {
				key = header + 1 + i
				break
			}
		}
		if key >= 0 {
			line := lines[key]
			indent := tomlHooksKeyRE.FindStringSubmatch(line)[1]
			lines[key] = indent + codexFlagLine + line[len(strings.TrimRight(line, "\r\n")):]
		} else {
			if !strings.HasSuffix(lines[header], "\n") {
				lines[header] += eol
			}
			lines = slices.Insert(lines, header+1, codexFlagLine+eol)
		}
		out = strings.Join(lines, "")
	case hasFeatures:
		return nil, fmt.Errorf("%s sets features outside a [features] table; refusing to overwrite it; add hooks = true to it by hand", path)
	default:
		out = string(raw)
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		if out != "" {
			out += "\n"
		}
		out += "[features] " + codexFlagMarker + "\n" + codexFlagLine + "\n"
	}

	after, err := decodeCodexLineEdit(path, []byte(out), codexAddWhat, "add it by hand")
	if err != nil {
		return nil, err
	}
	if !codexOnlyHooksDiffers(before, after, true) {
		return nil, fmt.Errorf("%s: cannot %s without changing other keys; refusing to overwrite it; add it by hand", path, codexAddWhat)
	}
	return []byte(out), nil
}

// removeCodexHooksFlag returns config.toml without the lines setup wrote: the
// marked hooks key, and the marked [features] header once its table holds
// nothing else (with the blank line setup put before it). A hooks key without
// the marker is the user's and stays. found is false when there was no
// marked key; raw then comes back unchanged. The result is decoded and
// refused unless the only change is features.hooks going away.
func removeCodexHooksFlag(path string, raw []byte) (out []byte, found bool, err error) {
	before, err := decodeCodexConfig(path, raw)
	if err != nil {
		return nil, false, err
	}
	lines := strings.SplitAfter(string(raw), "\n")
	header, end := codexFeaturesTable(lines)
	if header < 0 {
		return raw, false, nil
	}
	key := -1
	for i, top := range codexTopLevelLines(lines, header+1, end) {
		if top && codexFlagLineRE.MatchString(strings.TrimRight(lines[header+1+i], "\r\n")) {
			key = header + 1 + i
			break
		}
	}
	if key < 0 {
		return raw, false, nil
	}
	lines = slices.Delete(lines, key, key+1)
	end--

	if codexFeaturesRE.MatchString(strings.TrimRight(lines[header], "\r\n")) {
		empty := true
		for _, l := range lines[header+1 : end] {
			if strings.TrimSpace(l) != "" {
				empty = false
				break
			}
		}
		if empty {
			from := header
			if from > 0 && strings.TrimSpace(lines[from-1]) == "" {
				from--
			}
			lines = slices.Delete(lines, from, header+1)
		}
	}
	out = []byte(strings.Join(lines, ""))

	after, err := decodeCodexLineEdit(path, out, codexRemoveWhat, "remove it by hand")
	if err != nil {
		return nil, false, err
	}
	if !codexOnlyHooksDiffers(after, before, false) {
		return nil, false, fmt.Errorf("%s: cannot %s without changing other keys; refusing to overwrite it; remove it by hand", path, codexRemoveWhat)
	}
	return out, true, nil
}

// codexAddWhat and codexRemoveWhat name each line edit in its refusals.
const (
	codexAddWhat    = "add [features] hooks = true"
	codexRemoveWhat = "remove setup's [features] hooks = true"
)

// decodeCodexLineEdit decodes config.toml as a line edit left it. An edit that
// no longer decodes is refused, saying what the edit was (what) and how to
// make it by hand (fix), so a misread file is never written.
func decodeCodexLineEdit(path string, out []byte, what, fix string) (map[string]any, error) {
	after, err := decodeCodexConfig(path, out)
	if err != nil {
		return nil, fmt.Errorf("%s: cannot %s by line edit (%v); refusing to overwrite it; %s", path, what, err, fix)
	}
	return after, nil
}

// codexOnlyHooksDiffers reports whether with is without plus features.hooks
// (true when wantTrue) and nothing else: a features table that holds only
// hooks in with may be missing from without. Both maps are modified.
func codexOnlyHooksDiffers(without, with map[string]any, wantTrue bool) bool {
	fm, ok := with["features"].(map[string]any)
	if !ok {
		return false
	}
	if wantTrue && fm["hooks"] != true {
		return false
	}
	delete(fm, "hooks")
	if bf, isMap := without["features"].(map[string]any); isMap {
		delete(bf, "hooks")
	} else if _, has := without["features"]; !has && len(fm) == 0 {
		delete(with, "features")
	}
	return reflect.DeepEqual(without, with)
}

// tomlBracketDepth returns how many arrays and inline tables are still open
// after line, given depth open before it, so a line inside a multi-line array
// value, such as [1, 2], is not read as a table header. multiline is the
// delimiter, three double or three single quotes, of a multi-line string
// still open before line, or "" when none is; the one still open after line
// is returned with depth, so a bracket, a header or a hooks key inside the
// string counts for nothing. A closer may carry up to two more quotes of its
// kind (`""""` is one quote of content, then `"""`); they are content, not
// the start of a one-line string. Brackets in a one-line string or a comment
// do not count either.
func tomlBracketDepth(line string, depth int, multiline string) (int, string) {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case multiline == `"""` && c == '\\':
			i++
		case multiline != "":
			if strings.HasPrefix(line[i:], multiline) {
				n := 3
				for n < 5 && i+n < len(line) && line[i+n] == multiline[0] {
					n++
				}
				i += n - 1
				multiline = ""
			}
		case quote == '"' && c == '\\':
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case strings.HasPrefix(line[i:], `"""`) || strings.HasPrefix(line[i:], "'''"):
			multiline = line[i : i+3]
			i += 2
		case c == '"' || c == '\'':
			quote = c
		case c == '#':
			return depth, multiline
		case c == '[' || c == '{':
			depth++
		case (c == ']' || c == '}') && depth > 0:
			depth--
		}
	}
	return depth, multiline
}
