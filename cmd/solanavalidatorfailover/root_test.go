package solanavalidatorfailover

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/log"
	appLogging "github.com/sol-strategies/solana-validator-failover/internal/logging"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeRootTestConfig(t *testing.T, level, format string) string {
	t.Helper()
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	content := "log:\n  level: " + level + "\n  format: " + format + "\nupdate:\n  check_on_startup: false\n"
	require.NoError(t, os.WriteFile(configFile, []byte(content), 0o644))
	return configFile
}

func resetRootTestState(t *testing.T) {
	t.Helper()
	previousConfigPath := configPath
	previousLogLevel := logLevel
	previousNoUpdateCheck := noUpdateCheck
	previousLoadedConfig := loadedConfig
	t.Cleanup(func() {
		configPath = previousConfigPath
		logLevel = previousLogLevel
		noUpdateCheck = previousNoUpdateCheck
		loadedConfig = previousLoadedConfig
		log.SetOutput(os.Stderr)
		appLogging.Configure("info", "text", "")
	})
}

func TestPersistentPreRun_UsesConfigLogging(t *testing.T) {
	resetRootTestState(t)
	configPath = writeRootTestConfig(t, "debug", "json")
	logLevel = ""
	noUpdateCheck = false
	appLogging.Configure("info", "text", "")
	var output bytes.Buffer
	log.SetOutput(&output)

	err := persistentPreRun(rootCmd, nil)
	require.NoError(t, err)
	log.Debug("configured-from-file")

	require.NotNil(t, loadedConfig)
	assert.Equal(t, "debug", loadedConfig.Log.Level)
	assert.Equal(t, log.DebugLevel, log.GetLevel())
	var record map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(output.String())), &record))
	assert.Equal(t, "configured-from-file", record["msg"])
}

func TestPersistentPreRun_CLILevelOverridesConfig(t *testing.T) {
	resetRootTestState(t)
	configPath = writeRootTestConfig(t, "warn", "text")
	logLevel = "debug"
	noUpdateCheck = false

	err := persistentPreRun(rootCmd, nil)

	require.NoError(t, err)
	assert.Equal(t, log.DebugLevel, log.GetLevel())
	assert.Equal(t, "warn", loadedConfig.Log.Level)
}

func TestNoPostVoteCheckFlag(t *testing.T) {
	flag := runCmd.Flags().Lookup("no-post-vote-check")
	require.NotNil(t, flag)
	previousValue, previousChanged := noPostVoteCheck, flag.Changed
	t.Cleanup(func() {
		noPostVoteCheck = previousValue
		flag.Changed = previousChanged
	})

	require.Equal(t, "false", flag.DefValue)
	assert.Contains(t, runCmd.UsageString(), "No-op on the validator that starts active")
	require.NoError(t, runCmd.ParseFlags([]string{"--no-post-vote-check"}))
	assert.True(t, noPostVoteCheck)
}

func TestRunFlagAliases(t *testing.T) {
	resetRootTestState(t)
	appLogging.Configure("warn", "json", "")
	for _, name := range []string{"now", "real", "to"} {
		require.Contains(t, runCmd.UsageString(), "--"+name)
	}

	const warning = "--now skips the local RPC health wait. On the active validator, it also skips the leader-slot wait."
	for _, tc := range []struct {
		name       string
		args       []string
		skipHealth bool
		skipLeader bool
		live       bool
		peer       string
		warn       bool
	}{
		{name: "defaults"},
		{name: "health only", args: []string{"--no-wait-for-healthy"}, skipHealth: true},
		{name: "leader only", args: []string{"--no-min-time-to-leader-slot"}, skipLeader: true},
		{name: "both existing flags", args: []string{"--no-min-time-to-leader-slot", "--no-wait-for-healthy"}, skipHealth: true, skipLeader: true},
		{name: "now", args: []string{"--now"}, skipHealth: true, skipLeader: true, warn: true},
		{name: "now with both flags", args: []string{"--no-wait-for-healthy", "--now", "--no-min-time-to-leader-slot"}, skipHealth: true, skipLeader: true, warn: true},
		{name: "now with explicit false wait flag", args: []string{"--now", "--no-wait-for-healthy=false"}, skipHealth: true, skipLeader: true, warn: true},
		{name: "now explicitly false", args: []string{"--now=false", "--no-wait-for-healthy"}, skipHealth: true},
		{name: "real", args: []string{"--real"}, live: true},
		{name: "not a drill", args: []string{"--not-a-drill"}, live: true},
		{name: "real last", args: []string{"--not-a-drill=false", "--real"}, live: true},
		{name: "not a drill last", args: []string{"--real", "--not-a-drill=false"}},
		{name: "to", args: []string{"--to", "backup"}, peer: "backup"},
		{name: "to-peer", args: []string{"--to-peer", "backup"}, peer: "backup"},
		{name: "to last", args: []string{"--to-peer", "backup", "--to", "other"}, peer: "other"},
		{name: "to-peer last", args: []string{"--to", "backup", "--to-peer", "other"}, peer: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{"now", "real", "not-a-drill", "no-wait-for-healthy", "no-min-time-to-leader-slot", "to", "to-peer"} {
				flag := runCmd.Flags().Lookup(name)
				value, changed := flag.Value.String(), flag.Changed
				t.Cleanup(func() {
					require.NoError(t, flag.Value.Set(value))
					flag.Changed = changed
				})
			}
			var output bytes.Buffer
			log.SetOutput(&output)
			require.NoError(t, runCmd.ParseFlags(tc.args))
			params := runFailoverParams()
			assert.Equal(t, tc.skipHealth, params.NoWaitForHealthy)
			assert.Equal(t, tc.skipLeader, params.NoMinTimeToLeaderSlot)
			assert.Equal(t, tc.live, params.NotADrill)
			assert.Equal(t, tc.peer, params.ToPeer)
			if tc.warn {
				var entry map[string]any
				require.NoError(t, json.Unmarshal(output.Bytes(), &entry))
				assert.Equal(t, warning, entry["msg"])
				assert.Equal(t, "warn", entry["level"])
			} else {
				assert.Empty(t, output.String())
			}
		})
	}
}

func TestRemovedTransferAndTowerFlags(t *testing.T) {
	for _, flag := range []string{"skip-tower-sync", "skip-history-transfer"} {
		require.Nil(t, runCmd.Flags().Lookup(flag))
		require.ErrorContains(t, runCmd.ParseFlags([]string{"--" + flag}), "unknown flag")
	}
	runCmd.Flags().VisitAll(func(flag *pflag.Flag) { require.NotContains(t, flag.Name, "tower") })
}
