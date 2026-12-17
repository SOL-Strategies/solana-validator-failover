package solanavalidatorfailover

import (
	"github.com/charmbracelet/log"
	"github.com/sol-strategies/solana-validator-failover/internal/validator"
	"github.com/spf13/cobra"
)

var (
	// Validator available to all commands
	notADrill             bool
	now                   bool
	noPostVoteCheck       bool
	noWaitForHealthy      bool
	noMinTimeToLeaderSlot bool
	autoConfirm           bool
	rollbackEnabled       bool
	toPeer                string
	runCmd                = &cobra.Command{
		Use:          "run",
		Short:        "run a failover - automatically detects what to do based on the node's role (active or passive)",
		SilenceUsage: true,
		Run: func(cmd *cobra.Command, args []string) {
			if loadedConfig == nil {
				log.Fatal("config was not loaded before running command")
			}

			v, err := validator.NewFromConfig(&loadedConfig.Validator)
			if err != nil {
				log.Fatal("failed to create validator", "err", err)
			}

			err = v.Failover(runFailoverParams())
			if err != nil {
				log.Fatal("failed to failover", "err", err)
			}
		},
	}
)

func runFailoverParams() validator.FailoverParams {
	if now {
		log.Warn("--now skips the local RPC health wait. On the active validator, it also skips the leader-slot wait.")
	}
	return validator.FailoverParams{
		NotADrill:             notADrill, // ignored when run on active node
		NoPostVoteCheck:       noPostVoteCheck,
		NoWaitForHealthy:      noWaitForHealthy || now,
		NoMinTimeToLeaderSlot: noMinTimeToLeaderSlot || now, // ignored when run on passive node
		AutoConfirm:           autoConfirm,
		RollbackEnabled:       rollbackEnabled,
		ToPeer:                toPeer,
	}
}

func init() {
	runCmd.Flags().BoolVar(&notADrill, "not-a-drill", false, "execute a live failover on the validator that starts passive. No-op on the validator that starts active")
	runCmd.Flags().BoolVar(&notADrill, "real", false, "alias for --not-a-drill. No-op on the validator that starts active")
	runCmd.Flags().BoolVar(&now, "now", false, "enable --no-wait-for-healthy and --no-min-time-to-leader-slot. Skip the local health wait on either validator and the leader-slot wait on the active validator")
	runCmd.Flags().BoolVar(&noPostVoteCheck, "no-post-vote-check", false, "skip post-failover voting verification on the validator that starts passive. No-op on the validator that starts active")
	runCmd.Flags().BoolVar(&noWaitForHealthy, "no-wait-for-healthy", false, "skip the local RPC health wait on either validator (<config.validator.rpc_address>/health)")
	runCmd.Flags().BoolVar(&noMinTimeToLeaderSlot, "no-min-time-to-leader-slot", false, "when run on an active node, don't wait until it has no leader slots in the next <config.validator.min_time_to_leader_slot> (default: 5m) - ignored when run on a passive node")
	runCmd.Flags().BoolVarP(&autoConfirm, "yes", "y", false, "automatically answer yes to all prompts")
	runCmd.Flags().BoolVarP(&rollbackEnabled, "rollback-enabled", "r", false, "force-enable rollback regardless of the rollback.enabled config value")
	runCmd.Flags().StringVar(&toPeer, "to-peer", "", "when run on an active node, auto-select a peer by name or IP address (skips interactive prompt)")
	runCmd.Flags().StringVar(&toPeer, "to", "", "alias for --to-peer. Select a peer by name or IP address on the active validator")
	rootCmd.AddCommand(runCmd)
}
