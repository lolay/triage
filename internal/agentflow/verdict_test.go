// Package agentflow holds tests for the agent state machine's workflow glue in
// .github/. There is no Go code to ship: go test skips dot-directories, so the
// tests live here to run under `make test`.
package agentflow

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
	repoRoot    = "../.."
	verdictYAML = repoRoot + "/.github/workflows/agent-verdict-apply.yml"
	readToken   = "github-token"
	patToken    = "maintainer-pat"
)

type step struct {
	Name string            `yaml:"name"`
	ID   string            `yaml:"id"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	Env  map[string]string `yaml:"env"`
	Run  string            `yaml:"run"`
}

type job struct {
	Needs       string            `yaml:"needs"`
	If          string            `yaml:"if"`
	Outputs     map[string]string `yaml:"outputs"`
	Concurrency map[string]any    `yaml:"concurrency"`
	Env         map[string]string `yaml:"env"`
	Steps       []step            `yaml:"steps"`
}

type workflow struct {
	Permissions map[string]string `yaml:"permissions"`
	Concurrency map[string]any    `yaml:"concurrency"`
	Jobs        map[string]job    `yaml:"jobs"`
}

func loadVerdictWorkflow(t *testing.T) workflow {
	t.Helper()
	raw, err := os.ReadFile(verdictYAML)
	require.NoError(t, err)
	var wf workflow
	require.NoError(t, yaml.Unmarshal(raw, &wf))
	return wf
}

// fakeGH logs every call with the token it was made with. It answers the
// permission lookup from FAKE_PERMISSION (or fails with FAKE_LOOKUP_ERROR) and
// label reads from FAKE_LABELS.
const fakeGH = `#!/usr/bin/env bash
echo "$GH_TOKEN $*" >> "$GH_LOG"
case "$1 $2" in
  "api "*)
    if [[ -n "$FAKE_LOOKUP_ERROR" ]]; then
      echo "gh: $FAKE_LOOKUP_ERROR" >&2
      exit 1
    fi
    echo "$FAKE_PERMISSION" ;;
  "issue view" | "pr view") printf '%s\n' "$FAKE_LABELS" ;;
esac
`

type comment struct {
	author      string
	permission  string // what the permission API says about author
	lookupError string // makes the permission API fail
	body        string
	labels      string
	bot         bool
	pr          bool
}

type result struct {
	applied    string   // label added, if any
	calls      []string // every gh call, "<token> <args>"
	gateFailed bool
	replied    bool // the workflow posted a comment
}

var expression = regexp.MustCompile(`\$\{\{\s*(.*?)\s*\}\}`)

// runVerdictWorkflow executes the workflow's own shell steps for one comment.
// The `if:` conditions it follows are pinned by TestVerdictWorkflow_Wiring.
func runVerdictWorkflow(t *testing.T, c comment) result {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the workflow runs on Linux runners only")
	}
	root, err := filepath.Abs(repoRoot)
	require.NoError(t, err)
	tmp := t.TempDir()
	log := filepath.Join(tmp, "gh.log")
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "gh"), []byte(fakeGH), 0o755)) //nolint:gosec // must be executable

	userType, isPR := "User", "false"
	if c.bot {
		userType = "Bot"
	}
	if c.pr {
		isPR = "true"
	}
	values := map[string]string{
		"github.event.comment.body":               c.body,
		"github.event.comment.user.login":         c.author,
		"github.event.comment.user.type":          userType,
		"github.event.issue.number":               "7",
		"github.event.issue.pull_request != null": isPR,
		"github.repository":                       "lolay/triage",
		"secrets.GITHUB_TOKEN":                    readToken,
		"secrets.GH_AW_AGENT_TOKEN":               patToken,
	}
	// An expression nobody listed is a wiring change this test must learn about.
	resolve := func(s string) string {
		return expression.ReplaceAllStringFunc(s, func(m string) string {
			v, ok := values[expression.FindStringSubmatch(m)[1]]
			require.True(t, ok, "unexpected expression %s", m)
			return v
		})
	}

	wf := loadVerdictWorkflow(t)
	run := func(jobName, stepName string) error {
		j := wf.Jobs[jobName]
		for _, s := range j.Steps {
			if s.Name != stepName {
				continue
			}
			output := filepath.Join(tmp, "output")
			require.NoError(t, os.WriteFile(output, nil, 0o600))
			cmd := exec.Command("bash", "-e", "-c", s.Run)
			cmd.Dir = root
			cmd.Env = []string{
				"PATH=" + tmp + string(os.PathListSeparator) + os.Getenv("PATH"),
				"GITHUB_OUTPUT=" + output, "GH_LOG=" + log, "TMPDIR=" + tmp,
				"FAKE_PERMISSION=" + c.permission, "FAKE_LOOKUP_ERROR=" + c.lookupError,
				"FAKE_LABELS=" + c.labels,
			}
			for _, env := range []map[string]string{j.Env, s.Env} {
				for k, v := range env {
					cmd.Env = append(cmd.Env, k+"="+resolve(v))
				}
			}
			out, err := cmd.CombinedOutput()
			t.Logf("%s:\n%s", stepName, out)
			written, readErr := os.ReadFile(output)
			require.NoError(t, readErr)
			for line := range strings.SplitSeq(strings.TrimSpace(string(written)), "\n") {
				if k, v, ok := strings.Cut(line, "="); ok {
					values["steps."+s.ID+".outputs."+k] = v
				}
			}
			return err
		}
		t.Fatalf("no step %q in job %q", stepName, jobName)
		return nil
	}

	var res result
	require.NoError(t, run("gate", "Parse verdict marker"))
	if values["steps.parse.outputs.found"] == "true" {
		res.gateFailed = run("gate", "Check verdict author") != nil
	}
	if !res.gateFailed && values["steps.author.outputs.trusted"] == "true" {
		for name, expr := range wf.Jobs["gate"].Outputs {
			values["needs.gate.outputs."+name] = resolve(expr)
		}
		require.NoError(t, run("apply", "Apply verdict with state-machine and override check"))
	}

	if raw, err := os.ReadFile(log); err == nil {
		res.calls = strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
	for _, call := range res.calls {
		if _, label, ok := strings.Cut(call, "--add-label "); ok {
			res.applied = label
		}
		res.replied = res.replied || strings.Contains(call, " comment 7 ")
	}
	return res
}

func TestVerdict_OutsiderChangesNothing(t *testing.T) {
	outsiders := map[string]comment{
		"public user":                 {author: "stranger", permission: "read"},
		"no access":                   {author: "stranger", permission: "none"},
		"read-only member (triage)":   {author: "member", permission: "read"},
		"unknown user":                {author: "ghost", lookupError: "ghost is not a user (HTTP 404)"},
		"github-actions":              {author: "github-actions[bot]", bot: true, permission: "write"},
		"other bot":                   {author: "renovate[bot]", bot: true, permission: "write"},
		"user named like Copilot":     {author: "Copilot", permission: "read"},
		"user named like Copilot bot": {author: "copilot-swe-agent", permission: "read"},
	}
	targets := map[string]comment{
		"plan an unlabeled issue": {body: "agent-verdict: agent-plan"},
		"plan a triaged issue":    {body: "agent-verdict: agent-plan", labels: "agent-triage"},
		"start deep implement":    {body: "agent-verdict: agent-deep", labels: "agent-plan"},
		"start exec implement":    {body: "agent-verdict: agent-exec", labels: "agent-plan"},
		"close an issue":          {body: "agent-verdict: agent-done", labels: "agent-deep"},
		"mark a PR safe":          {body: "agent-verdict: maintainer-pr-safe", pr: true},
		"illegal verdict":         {body: "agent-verdict: nonsense", labels: "agent-plan"},
	}
	for who, o := range outsiders {
		for what, c := range targets {
			t.Run(who+"/"+what, func(t *testing.T) {
				c.author, c.bot, c.permission, c.lookupError = o.author, o.bot, o.permission, o.lookupError
				res := runVerdictWorkflow(t, c)
				assert.False(t, res.gateFailed, "an outsider is a quiet no-op, not a failed run")
				assert.Empty(t, res.applied)
				assert.False(t, res.replied)
				for _, call := range res.calls {
					assert.Equal(t, readToken+" api repos/lolay/triage/collaborators/"+c.author+"/permission --jq .permission", call)
				}
			})
		}
	}
}

func TestVerdict_TrustedAuthors(t *testing.T) {
	// gh-aw phases comment with a maintainer's PAT, so they are the first case.
	for _, tc := range []struct {
		name string
		want string
		c    comment
	}{
		{"triage -> plan", "agent-plan", comment{author: "maint", permission: "admin", body: "agent-verdict: agent-plan", labels: "bug\nagent-triage"}},
		{"triage -> park", "maintainer-only", comment{author: "maint", permission: "write", body: "agent-verdict: maintainer-only\n\nout of scope", labels: "agent-triage"}},
		{"plan -> deep, CRLF and leading blank line", "agent-deep", comment{author: "maint", permission: "write", body: "\r\nagent-verdict: agent-deep\r\n\r\n## Plan", labels: "agent-plan"}},
		{"plan -> exec", "agent-exec", comment{author: "maint", permission: "write", body: "agent-verdict: agent-exec", labels: "agent-plan"}},
		{"review -> safe", "maintainer-pr-safe", comment{author: "maint", permission: "admin", body: "agent-verdict: maintainer-pr-safe", pr: true, labels: "copilot-pr"}},
		{"park an unlabeled issue", "maintainer-only", comment{author: "maint", permission: "write", body: "agent-verdict: maintainer-only"}},
		{"Copilot: done", "agent-done", comment{author: "Copilot", bot: true, body: "agent-verdict: agent-done", labels: "agent-deep"}},
		{"Copilot: needs input", "originator-input", comment{author: "Copilot", bot: true, body: "agent-verdict: originator-input", labels: "agent-exec"}},
		{"Copilot, old login: decide", "maintainer-decide", comment{author: "copilot-swe-agent[bot]", bot: true, body: "agent-verdict: maintainer-decide", labels: "agent-deep"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runVerdictWorkflow(t, tc.c)
			assert.Equal(t, tc.want, res.applied)
			assert.False(t, res.replied)
			assert.True(t, strings.HasPrefix(res.calls[len(res.calls)-1], patToken+" "),
				"the label must be applied with the PAT, or the next phase never fires")
		})
	}
}

func TestVerdict_CopilotCannotAdvanceOrVouch(t *testing.T) {
	for _, c := range []comment{
		{body: "agent-verdict: agent-plan", labels: "agent-triage"},
		{body: "agent-verdict: agent-deep", labels: "agent-plan"},
		{body: "agent-verdict: agent-exec", labels: "agent-plan"},
		{body: "agent-verdict: maintainer-pr-safe", pr: true, labels: "copilot-pr"},
	} {
		t.Run(c.body, func(t *testing.T) {
			c.author, c.bot = "Copilot", true
			res := runVerdictWorkflow(t, c)
			assert.False(t, res.gateFailed)
			assert.Empty(t, res.calls)
		})
	}
}

func TestVerdict_UnlabeledIssueRejectsAgentPlan(t *testing.T) {
	res := runVerdictWorkflow(t, comment{author: "maint", permission: "admin", body: "agent-verdict: agent-plan", labels: "bug"})
	assert.Empty(t, res.applied)
	assert.True(t, res.replied, "a maintainer gets told why")
}

func TestVerdict_FailedLookupFailsTheRun(t *testing.T) {
	for _, msg := range []string{"API rate limit exceeded (HTTP 403)", "Bad Gateway (HTTP 502)", "error connecting to api.github.com"} {
		t.Run(msg, func(t *testing.T) {
			res := runVerdictWorkflow(t, comment{author: "maint", lookupError: msg, body: "agent-verdict: agent-plan", labels: "agent-triage"})
			assert.True(t, res.gateFailed)
			assert.Empty(t, res.applied)
			assert.False(t, res.replied)
		})
	}
}

func TestVerdict_OrdinaryCommentsSkipTheLookup(t *testing.T) {
	for _, body := range []string{"", "Looks good", "see below\nagent-verdict: agent-plan", "> agent-verdict: agent-plan", "`agent-verdict: agent-plan`", "agent-verdict: agent-plan; rm -rf /"} {
		t.Run(body, func(t *testing.T) {
			assert.Empty(t, runVerdictWorkflow(t, comment{author: "maint", permission: "admin", body: body, labels: "agent-triage"}).calls)
		})
	}
}

// The runner above follows these conditions by hand, so pin them, along with
// what keeps the PAT and the concurrency slot out of an outsider's reach.
func TestVerdictWorkflow_Wiring(t *testing.T) {
	wf := loadVerdictWorkflow(t)
	require.Len(t, wf.Jobs, 2)
	gate, apply := wf.Jobs["gate"], wf.Jobs["apply"]

	require.Len(t, gate.Steps, 3)
	assert.Empty(t, gate.Steps[0].If)
	assert.True(t, strings.HasPrefix(gate.Steps[1].Uses, "actions/checkout@"))
	assert.Equal(t, "steps.parse.outputs.found == 'true'", gate.Steps[1].If)
	assert.Equal(t, "steps.parse.outputs.found == 'true'", gate.Steps[2].If)

	assert.Equal(t, "gate", apply.Needs)
	assert.Equal(t, "needs.gate.outputs.trusted == 'true'", apply.If)
	require.Len(t, apply.Steps, 1)

	assert.Equal(t, map[string]string{"contents": "read"}, wf.Permissions)
	for _, env := range []map[string]string{gate.Env, gate.Steps[0].Env, gate.Steps[1].Env, gate.Steps[2].Env} {
		for k, v := range env {
			assert.NotContains(t, v, "GH_AW_AGENT_TOKEN", k)
		}
	}
	assert.Empty(t, wf.Concurrency, "workflow-level concurrency lets an outsider's run displace a queued verdict")
	assert.Empty(t, gate.Concurrency)
	assert.NotEmpty(t, apply.Concurrency)
}
