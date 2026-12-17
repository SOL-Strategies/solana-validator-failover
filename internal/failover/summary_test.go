package failover

import (
	"testing"

	"github.com/sol-strategies/solana-validator-failover/internal/identities"
	"github.com/stretchr/testify/require"
)

func TestLiveModeReminder(t *testing.T) {
	ids := &identities.Identities{Active: &identities.Identity{}, Passive: &identities.Identity{}}
	active := NodeInfo{Hostname: "source", Identities: ids}
	passive := NodeInfo{Hostname: "destination", Identities: ids}
	const reminder = "To run a live failover, re-run on the passive validator with --real or --not-a-drill."

	t.Run("dry run", func(t *testing.T) {
		plan, err := RenderFailoverPlan(PlanData{IsDryRun: true, ActiveNodeInfo: active, PassiveNodeInfo: passive})
		require.NoError(t, err)
		require.Contains(t, plan, reminder)

		summary, err := RenderFailoverSummary(SummaryData{
			IsDryRun: true, OrigActiveNode: active, OrigPassiveNode: passive, Voting: VotingResult{Status: "dry-run"},
		})
		require.NoError(t, err)
		require.Regexp(t, `not performed \(dry run\)[^\n]*\n[^\n]*To run a live failover`, summary)
		require.Contains(t, summary, reminder)
	})

	t.Run("live", func(t *testing.T) {
		plan, err := RenderFailoverPlan(PlanData{ActiveNodeInfo: active, PassiveNodeInfo: passive})
		require.NoError(t, err)
		require.NotContains(t, plan, reminder)

		summary, err := RenderFailoverSummary(SummaryData{SuccessfullyCompleted: true, OrigActiveNode: active, OrigPassiveNode: passive})
		require.NoError(t, err)
		require.NotContains(t, summary, reminder)
	})
}
