package quickstart

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// BuildManifestFromModels rebuilds the synthetic manifest JSON from an
// OpenAI-compatible /models API response. SelectFamilies picks one id per
// family of the base manifest, and those picks, in family order, become
// models; signup_url, referral, provider and families are copied from the base
// unchanged (none of them come from /models). A family with no eligible id
// fails the build with the family named, so a transient or changed /models
// list can never ship a manifest missing a model line the wizard offers.
// Output is 2-space indented with a trailing newline to match the committed
// synthetic.json.
func BuildManifestFromModels(apiResp []byte, base *Manifest) ([]byte, error) {
	ids, missing, err := SelectFamilies(apiResp, base.Families)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		quoted := make([]string, len(missing))
		for i, name := range missing {
			quoted[i] = strconv.Quote(name)
		}
		return nil, fmt.Errorf("refusing to write manifest: /models has no eligible model for family %s", strings.Join(quoted, ", "))
	}

	updated := *base
	updated.Models = ids
	if err := updated.validate(); err != nil {
		return nil, err
	}

	out, err := json.MarshalIndent(updated, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding manifest: %w", err)
	}
	return append(out, '\n'), nil
}

// RunRefresh is the entry point for the scheduled manifest-refresh job: it reads
// a /models response from in, rebuilds the manifest atop the embedded base, and
// writes the result to out. It returns a process exit code (0 success, 1 error).
func RunRefresh(args []string, in io.Reader, out, errOut io.Writer) int {
	base, err := LoadManifest()
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "refresh:", err)
		return 1
	}
	apiResp, err := io.ReadAll(in)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "refresh: reading input:", err)
		return 1
	}
	result, err := BuildManifestFromModels(apiResp, base)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "refresh:", err)
		return 1
	}
	if _, err := out.Write(result); err != nil {
		_, _ = fmt.Fprintln(errOut, "refresh: writing output:", err)
		return 1
	}
	return 0
}
