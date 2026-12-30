// Package workflows tests the shell embedded in .github/workflows. The scripts
// are read out of the workflow file and run as written, so a test can't drift
// from what GitHub Actions executes.
package workflows

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	workflowDir = "../../.github/workflows"

	gateToken  = "github-token"
	applyToken = "agent-pat"
	lookupLog  = gateToken + " api repos/lolay/triage/collaborators/"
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

// comment is the issue_comment event under test.
type comment struct {
	login, userType string
	body            string
	labels          string
	onPR            bool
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

// runVerdict plays one comment through agent-verdict-apply.yml. It returns the
// gh calls made and whether the gate job passed.
func runVerdict(t *testing.T, c comment) (calls []string, gateOK bool) {
	t.Helper()
	wf := loadWorkflow(t, "agent-verdict-apply.yml")
	require.Len(t, wf.Jobs, 2)
	gate, apply := wf.Jobs["gate"], wf.Jobs["apply"]
	require.Equal(t, "gate", apply.Needs)

	dir := t.TempDir()
	log := filepath.Join(dir, "gh.log")
	require.NoError(t, os.WriteFile(log, nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(fakeGH), 0o755))

	isPR := "false"
	if c.onPR {
		isPR = "true"
	}
	r := &runner{
		dir: dir,
		env: []string{
			"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"FAKE_GH_LOG=" + log,
			"FAKE_LABELS=" + c.labels,
		},
		exprs: map[string]string{
			"secrets.GITHUB_TOKEN":                    gateToken,
			"secrets.GH_AW_AGENT_TOKEN":               applyToken,
			"github.repository":                       "lolay/triage",
			"github.event.issue.number":               "7",
			"github.event.issue.pull_request != null": isPR,
			"github.event.comment.user.login":         c.login,
			"github.event.comment.user.type":          c.userType,
			"github.event.comment.body":               c.body,
		},
	}

	gateOK = r.runJob(t, "gate", gate)
	if gateOK && r.cond(t, apply.If) {
		assert.True(t, r.runJob(t, "apply", apply), "apply job failed")
	}

	data, err := os.ReadFile(log)
	require.NoError(t, err)
	for line := range strings.Lines(string(data)) {
		calls = append(calls, strings.TrimSpace(line))
	}
	return calls, gateOK
}

func skipWithoutBash(t *testing.T) {
	t.Helper()
	// The workflow runs on ubuntu-latest only.
	if runtime.GOOS == "windows" {
		t.Skip("workflow scripts run on Linux")
	}
}

func TestVerdictApply_IgnoredAuthors(t *testing.T) {
	skipWithoutBash(t)
	cases := map[string]comment{
		"outsider, new issue":              {login: "outsider", userType: "User", body: "agent-verdict: agent-plan"},
		"outsider, parks new issue":        {login: "outsider", userType: "User", body: "agent-verdict: maintainer-only"},
		"outsider, triage to plan":         {login: "outsider", userType: "User", body: "agent-verdict: agent-plan", labels: "agent-triage"},
		"outsider, plan to exec":           {login: "outsider", userType: "User", body: "agent-verdict: agent-exec", labels: "agent-plan"},
		"outsider, plan to deep":           {login: "outsider", userType: "User", body: "agent-verdict: agent-deep", labels: "agent-plan"},
		"outsider, blesses PR":             {login: "outsider", userType: "User", body: "agent-verdict: maintainer-pr-safe", onPR: true},
		"outsider, would-be rejection":     {login: "outsider", userType: "User", body: "agent-verdict: nonsense", labels: "agent-done"},
		"outsider, would-be suppression":   {login: "outsider", userType: "User", body: "agent-verdict: agent-plan", labels: "maintainer-only"},
		"user account with a Copilot name": {login: "Copilot", userType: "User", body: "agent-verdict: agent-done", labels: "agent-exec"},
		"github-actions":                   {login: "github-actions[bot]", userType: "Bot", body: "agent-verdict: agent-exec", labels: "agent-plan"},
		"renovate":                         {login: "renovate[bot]", userType: "Bot", body: "agent-verdict: agent-exec", labels: "agent-plan"},
		"bot with a write user's name":     {login: "write-user", userType: "Bot", body: "agent-verdict: agent-exec", labels: "agent-plan"},
		"missing author":                   {body: "agent-verdict: agent-exec", labels: "agent-plan"},
		"Copilot, blesses PR":              {login: "Copilot", userType: "Bot", body: "agent-verdict: maintainer-pr-safe", onPR: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			calls, ok := runVerdict(t, c)
			assert.True(t, ok, "a disallowed author exits quietly, not red")
			for _, call := range calls {
				assert.True(t, strings.HasPrefix(call, lookupLog), "unexpected gh call: %s", call)
			}
		})
	}
}

func TestVerdictApply_AllowedAuthors(t *testing.T) {
	skipWithoutBash(t)
	cases := map[string]struct {
		label string
		c     comment
	}{
		// gh-aw phases post with a maintainer's PAT, so they look like admin-user.
		"gh-aw triage":         {"agent-plan", comment{login: "admin-user", userType: "User", body: "agent-verdict: agent-plan", labels: "agent-triage"}},
		"gh-aw plan":           {"agent-deep", comment{login: "admin-user", userType: "User", body: "\nagent-verdict: agent-deep\n\n## Plan\n", labels: "bug\nagent-plan"}},
		"gh-aw review":         {"maintainer-pr-safe", comment{login: "admin-user", userType: "User", body: "agent-verdict: maintainer-pr-safe", labels: "copilot-pr", onPR: true}},
		"write collaborator":   {"agent-exec", comment{login: "write-user", userType: "User", body: "agent-verdict: agent-exec", labels: "agent-plan"}},
		"park unlabeled":       {"maintainer-only", comment{login: "write-user", userType: "User", body: "agent-verdict: maintainer-only"}},
		"Copilot empty diff":   {"agent-done", comment{login: "Copilot", userType: "Bot", body: "agent-verdict: agent-done\n\nAlready there.", labels: "agent-exec"}},
		"Copilot app login":    {"originator-input", comment{login: "copilot-swe-agent[bot]", userType: "Bot", body: "agent-verdict: originator-input", labels: "agent-deep"}},
		"CRLF from the web UI": {"agent-exec", comment{login: "admin-user", userType: "User", body: "agent-verdict: agent-exec\r\n\r\nGo.", labels: "agent-plan"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			calls, ok := runVerdict(t, tc.c)
			require.True(t, ok)
			require.NotEmpty(t, calls)
			kind := "issue"
			if tc.c.onPR {
				kind = "pr"
			}
			assert.Equal(t, applyToken+" "+kind+" edit 7 --repo lolay/triage --add-label "+tc.label, calls[len(calls)-1])
		})
	}
}

func TestVerdictApply_AllowedAuthorWithoutTransition(t *testing.T) {
	skipWithoutBash(t)
	cases := map[string]struct {
		wantOut string // text of the follow-up comment; empty means no write at all
		c       comment
	}{
		"no state label can't skip triage": {"rejected", comment{login: "admin-user", userType: "User", body: "agent-verdict: agent-plan"}},
		"override label wins":              {"suppressed", comment{login: "admin-user", userType: "User", body: "agent-verdict: agent-exec", labels: "maintainer-decide"}},
		"ordinary comment":                 {"", comment{login: "admin-user", userType: "User", body: "LGTM\nagent-verdict: agent-exec", labels: "agent-plan"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			calls, ok := runVerdict(t, tc.c)
			require.True(t, ok)
			log := strings.Join(calls, "\n")
			assert.NotContains(t, log, "--add-label")
			if tc.wantOut == "" {
				assert.NotContains(t, log, applyToken)
				return
			}
			assert.Contains(t, log, "issue comment 7")
			assert.Contains(t, log, tc.wantOut)
		})
	}
}

func TestVerdictApply_LookupFailureAppliesNothing(t *testing.T) {
	skipWithoutBash(t)
	calls, ok := runVerdict(t, comment{login: "api-down", userType: "User", body: "agent-verdict: agent-exec", labels: "agent-plan"})
	assert.False(t, ok, "a failed lookup should be visible as a red run")
	assert.Len(t, calls, 1)
}

// An outsider's run must not enter the concurrency group: GitHub cancels the
// older pending entry, which could be a real verdict.
func TestVerdictApply_ConcurrencyIsOnApplyJob(t *testing.T) {
	wf := loadWorkflow(t, "agent-verdict-apply.yml")
	assert.Nil(t, wf.Concurrency)
	assert.Nil(t, wf.Jobs["gate"].Concurrency)
	assert.NotNil(t, wf.Jobs["apply"].Concurrency)
}

// Every Copilot login copilot-pr-stamp.yml recognizes must pass the gate.
func TestVerdictApply_KnowsStampedCopilotLogins(t *testing.T) {
	skipWithoutBash(t)
	cond := loadWorkflow(t, "copilot-pr-stamp.yml").Jobs["stamp"].If
	logins := regexp.MustCompile(`user\.login == '([^']+)'`).FindAllStringSubmatch(cond, -1)
	require.NotEmpty(t, logins)
	for _, m := range logins {
		calls, ok := runVerdict(t, comment{login: m[1], userType: "Bot", body: "agent-verdict: agent-done", labels: "agent-exec"})
		require.True(t, ok)
		assert.Contains(t, strings.Join(calls, "\n"), "--add-label agent-done", "gate doesn't know %s", m[1])
	}
}
