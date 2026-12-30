package workflows

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	tickedBox   = "### Agent first pass\n\n- [X] Let an AI agent take a first pass at this issue."
	untickedBox = "### Agent first pass\n\n- [ ] Let an AI agent take a first pass at this issue."
	labeled     = applyToken + " issue edit 7 --repo lolay/triage --add-label agent-triage"
)

func TestLabelFromTemplate(t *testing.T) {
	skipWithoutBash(t)
	cases := map[string]struct {
		login, userType, body string
		wantLabel, wantRed    bool
	}{
		"maintainer ticks the box":    {login: "admin-user", userType: "User", body: tickedBox, wantLabel: true},
		"write user ticks the box":    {login: "write-user", userType: "User", body: tickedBox, wantLabel: true},
		"maintainer leaves it alone":  {login: "admin-user", userType: "User", body: untickedBox},
		"outsider ticks the box":      {login: "outsider", userType: "User", body: tickedBox},
		"bot ticks the box":           {login: "renovate[bot]", userType: "Bot", body: tickedBox},
		"missing filer":               {body: tickedBox},
		"failed lookup labels nobody": {login: "api-down", userType: "User", body: tickedBox, wantRed: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, ghCalls := newRunner(t, "", map[string]string{
				"github.event.issue.user.login": tc.login,
				"github.event.issue.user.type":  tc.userType,
				"github.event.issue.body":       tc.body,
			})
			ok := r.runJob(t, "label", loadWorkflow(t, "label-from-template.yml").Jobs["apply-agent-label"])
			assert.Equal(t, tc.wantRed, !ok)

			var writes []string
			for _, call := range ghCalls() {
				if !isLookup(call) {
					writes = append(writes, call)
				}
			}
			if tc.wantLabel {
				assert.Equal(t, []string{labeled}, writes)
			} else {
				assert.Empty(t, writes)
			}
		})
	}
}

// The workflow greps for the option's text, so the forms must keep it.
func TestLabelFromTemplate_MatchesIssueForms(t *testing.T) {
	for _, form := range []string{"bug_report.yml", "feature_request.yml"} {
		data, err := os.ReadFile(filepath.Join("../../.github/ISSUE_TEMPLATE", form))
		require.NoError(t, err)
		require.NoError(t, yaml.Unmarshal(data, new(any)), form)
		assert.Contains(t, string(data), "- label: Let an AI agent take a first pass", form)
	}
}
