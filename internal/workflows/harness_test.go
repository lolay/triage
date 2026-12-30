// Package workflows tests the shell embedded in .github/workflows. The scripts
// are read out of the workflow file and run as written, so a test can't drift
// from what GitHub Actions executes.
package workflows

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"
)

const (
	workflowDir = "../../.github/workflows"

	gateToken  = "github-token"
	applyToken = "agent-pat"
)

// fakeGH logs "<token> <args>" per call. Permission lookups answer by login;
// label reads answer from $FAKE_LABELS.
const fakeGH = `#!/usr/bin/env bash
printf '%s %s\n' "$GH_TOKEN" "$*" >> "$FAKE_GH_LOG"
case "$1 $2" in
  "api repos/lolay/triage/collaborators/admin-user/permission") echo admin ;;
  "api repos/lolay/triage/collaborators/write-user/permission") echo write ;;
  "api repos/lolay/triage/collaborators/api-down/permission") echo "HTTP 502" >&2; exit 1 ;;
  "api repos/lolay/triage/collaborators/"*) echo read ;;
  "issue view" | "pr view") printf '%s\n' "$FAKE_LABELS" ;;
esac
`

type workflow struct {
	Concurrency any            `yaml:"concurrency"`
	Jobs        map[string]job `yaml:"jobs"`
}

type job struct {
	If          string            `yaml:"if"`
	Needs       string            `yaml:"needs"`
	Env         map[string]string `yaml:"env"`
	Outputs     map[string]string `yaml:"outputs"`
	Concurrency any               `yaml:"concurrency"`
	Steps       []step            `yaml:"steps"`
}

type step struct {
	ID  string            `yaml:"id"`
	If  string            `yaml:"if"`
	Env map[string]string `yaml:"env"`
	Run string            `yaml:"run"`
}

func loadWorkflow(t *testing.T, name string) workflow {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workflowDir, name))
	require.NoError(t, err)
	var wf workflow
	require.NoError(t, yaml.Unmarshal(data, &wf))
	return wf
}

var (
	exprRE = regexp.MustCompile(`\$\{\{\s*(.*?)\s*\}\}`)
	condRE = regexp.MustCompile(`^(\S+) (==|!=) '(.*)'$`)
)

// runner evaluates the small subset of Actions semantics the workflow uses.
type runner struct {
	exprs map[string]string
	dir   string
	env   []string
}

func (r *runner) expand(t *testing.T, s string) string {
	t.Helper()
	return exprRE.ReplaceAllStringFunc(s, func(m string) string {
		name := exprRE.FindStringSubmatch(m)[1]
		v, ok := r.exprs[name]
		if !ok {
			// Unset outputs of known steps and jobs are empty in Actions; any
			// other unknown expression is a mistake in the workflow or here.
			require.Contains(t, name, ".outputs.", "unknown expression %q", name)
		}
		return v
	})
}

func (r *runner) cond(t *testing.T, s string) bool {
	t.Helper()
	if s == "" {
		return true
	}
	m := condRE.FindStringSubmatch(s)
	require.NotNil(t, m, "unsupported if: %q", s)
	return (r.exprs[m[1]] == m[3]) == (m[2] == "==")
}

// runJob runs the job's steps in order and reports whether they all passed.
func (r *runner) runJob(t *testing.T, name string, j job) bool {
	t.Helper()
	for _, s := range j.Steps {
		if !r.cond(t, s.If) {
			continue
		}
		script := filepath.Join(r.dir, "step.sh")
		output := filepath.Join(r.dir, "output")
		require.NoError(t, os.WriteFile(script, []byte(s.Run), 0o600))
		require.NoError(t, os.WriteFile(output, nil, 0o600))

		cmd := exec.Command("bash", "-e", script)
		cmd.Env = append(cmd.Environ(), r.env...)
		cmd.Env = append(cmd.Env, "GITHUB_OUTPUT="+output)
		for _, env := range []map[string]string{j.Env, s.Env} {
			for k, v := range env {
				cmd.Env = append(cmd.Env, k+"="+r.expand(t, v))
			}
		}
		out, err := cmd.CombinedOutput()
		t.Logf("%s/%s: %s", name, s.ID, out)
		if err != nil {
			return false
		}

		data, err := os.ReadFile(output)
		require.NoError(t, err)
		for line := range strings.Lines(string(data)) {
			k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
			r.exprs["steps."+s.ID+".outputs."+k] = v
		}
	}
	for k, v := range j.Outputs {
		r.exprs["needs."+name+".outputs."+k] = r.expand(t, v)
	}
	return true
}

// newRunner puts the fake gh on PATH. calls returns the gh calls made so far.
func newRunner(t *testing.T, labels string, event map[string]string) (r *runner, calls func() []string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "gh.log")
	require.NoError(t, os.WriteFile(log, nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(fakeGH), 0o755))

	r = &runner{
		dir: dir,
		env: []string{
			"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"FAKE_GH_LOG=" + log,
			"FAKE_LABELS=" + labels,
		},
		exprs: map[string]string{
			"secrets.GITHUB_TOKEN":      gateToken,
			"secrets.GH_AW_AGENT_TOKEN": applyToken,
			"github.repository":         "lolay/triage",
			"github.event.issue.number": "7",
		},
	}
	maps.Copy(r.exprs, event)

	return r, func() []string {
		data, err := os.ReadFile(log)
		require.NoError(t, err)
		var out []string
		for line := range strings.Lines(string(data)) {
			out = append(out, strings.TrimSpace(line))
		}
		return out
	}
}

func skipWithoutBash(t *testing.T) {
	t.Helper()
	// The workflow runs on ubuntu-latest only.
	if runtime.GOOS == "windows" {
		t.Skip("workflow scripts run on Linux")
	}
}

// isLookup reports whether a gh call is the read-only permission check.
func isLookup(call string) bool {
	return strings.HasPrefix(call, gateToken+" api repos/lolay/triage/collaborators/")
}
