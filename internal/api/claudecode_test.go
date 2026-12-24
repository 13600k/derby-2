package api

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/store"
)

// TestRealClaudeCode runs the installed Claude Code with a made-up login, against
// this router and a stand-in for Anthropic. It needs DERBY2_CLAUDE_CODE=claude.
// Nothing leaves the machine, and nobody's real login is touched.
func TestRealClaudeCode(t *testing.T) {
	bin := os.Getenv("DERBY2_CLAUDE_CODE")
	if bin == "" {
		t.Skip("set DERBY2_CLAUDE_CODE to the program to run")
	}
	const model = "claude-sonnet-5-6"
	for _, x := range []struct {
		name, how  string
		others     []dialect.Format
		want       string // in what it prints
		calls      int    // that reach Anthropic
		handedOver bool
	}{
		{"plan works", "", []dialect.Format{dialect.Chat}, "plan", 1, false},
		{"plan spent", "spent", []dialect.Format{dialect.Chat}, "a", 1, true},
		{"plan spent, nobody else", "spent", nil, "hit your 5-hour limit", 1, false},
		{"login expired", "expired", []dialect.Format{dialect.Chat}, "a", 2, true},
	} {
		t.Run(x.name, func(t *testing.T) {
			g, p := newPlanRig(t, x.others...)
			g.edit(func(e *store.Edit) {
				e.Models[0].Aliases = []string{model}
				e.Models[0].Members[0].Model = model
			})
			p.set(login, x.how)
			home := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "-p", "Say hello", "--model", model)
			cmd.Dir = home
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CLAUDE_CONFIG_DIR=" + filepath.Join(home, ".claude"), "TERM=dumb", "DISABLE_AUTOUPDATER=1",
				"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "CLAUDE_CODE_OAUTH_TOKEN=" + login, "ANTHROPIC_BASE_URL=" + g.url, "ANTHROPIC_CUSTOM_HEADERS=x-derby2-key: " + g.key}
			out, _ := cmd.CombinedOutput()
			t.Logf("%s", out)
			if !strings.Contains(string(out), x.want) || p.count() != x.calls {
				t.Errorf("%d calls to Anthropic, printed %q", p.count(), out)
			}
			for _, c := range p.calls {
				if c.Header.Get("Authorization") != "Bearer "+login || !strings.Contains(c.Header.Get("Anthropic-Beta"), "oauth-") || c.Header.Get(ownKey) != "" {
					t.Errorf("%v", c.Header)
				}
			}
			if x.handedOver && (len(g.fakes[0].Requests()) == 0 || strings.Contains(g.fakes[0].Requests()[0].Header.Get("Authorization"), login)) {
				t.Error("the other member did not get the request with its own key")
			}
		})
	}
}
