package workflows

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// comment is the issue_comment event under test.
type comment struct {
	login, userType string
	body            string
	labels          string
	onPR            bool
}

// runVerdict plays one comment through agent-verdict-apply.yml. It returns the
// gh calls made and whether the gate job passed.
func runVerdict(t *testing.T, c comment) (calls []string, gateOK bool) {
	t.Helper()
	wf := loadWorkflow(t, "agent-verdict-apply.yml")
	require.Len(t, wf.Jobs, 2)
	gate, apply := wf.Jobs["gate"], wf.Jobs["apply"]
	require.Equal(t, "gate", apply.Needs)

	r, ghCalls := newRunner(t, c.labels, map[string]string{
		"github.event.issue.pull_request != null": strconv.FormatBool(c.onPR),
		"github.event.comment.user.login":         c.login,
		"github.event.comment.user.type":          c.userType,
		"github.event.comment.body":               c.body,
	})
	gateOK = r.runJob(t, "gate", gate)
	if gateOK && r.cond(t, apply.If) {
		assert.True(t, r.runJob(t, "apply", apply), "apply job failed")
	}
	return ghCalls(), gateOK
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
				assert.True(t, isLookup(call), "unexpected gh call: %s", call)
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
