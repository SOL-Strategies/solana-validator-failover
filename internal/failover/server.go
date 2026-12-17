package failover

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/huh/spinner"
	"github.com/charmbracelet/log"
	"github.com/quic-go/quic-go"
	"github.com/sol-strategies/solana-validator-failover/internal/constants"
	"github.com/sol-strategies/solana-validator-failover/internal/hooks"
	"github.com/sol-strategies/solana-validator-failover/internal/solana"
	"github.com/sol-strategies/solana-validator-failover/internal/style"
	"github.com/sol-strategies/solana-validator-failover/internal/utils"
	pkgconstants "github.com/sol-strategies/solana-validator-failover/pkg/constants"
)

// ServerConfig is the configuration for the failover server
type ServerConfig struct {
	Port              int
	HeartbeatInterval string
	StreamTimeout     string
	PassiveNodeInfo   *NodeInfo
	SolanaRPCClient   solana.ClientInterface
	RPCURL            string
	IsDryRunFailover  bool
	NoPostVoteCheck   bool
	Hooks             hooks.FailoverHooks
	MonitorConfig     MonitorConfig
	AutoConfirm       bool
	Rollback          hooks.RollbackConfig
	// TLSConfig is an optional mTLS config. When non-nil, the server requires
	// connecting clients to present a certificate signed by the configured CA.
	// When nil, an ephemeral self-signed certificate is used (no client auth).
	TLSConfig           *tls.Config
	HandoffTimeout      time.Duration
	HandoffPollInterval time.Duration
}

// Server is the failover server - run by the passive node
type Server struct {
	port                int
	listenAddr          string
	tlsConfig           *tls.Config
	transport           *quic.Transport
	listener            *quic.Listener
	heartbeatInterval   time.Duration
	streamTimeout       time.Duration
	ctx                 context.Context
	cancel              context.CancelFunc
	logger              *log.Logger
	passiveNodeInfo     *NodeInfo
	solanaRPCClient     solana.ClientInterface
	rpcURL              string
	failoverStream      *Stream
	isDryRunFailover    bool
	noPostVoteCheck     bool
	activeConn          *quic.Conn
	hooks               hooks.FailoverHooks
	monitorConfig       MonitorConfig
	autoConfirm         bool
	rollback            hooks.RollbackConfig
	mtlsEnabled         bool
	handoffTimeout      time.Duration
	handoffPollInterval time.Duration
}

// NewServerFromConfig creates a new failover server from a configuration
func NewServerFromConfig(config ServerConfig) (*Server, error) {
	var serverTLSConfig *tls.Config
	mtlsEnabled := config.TLSConfig != nil
	if mtlsEnabled {
		cloned := config.TLSConfig.Clone()
		cloned.NextProtos = []string{ProtocolName}
		serverTLSConfig = cloned
	} else {
		tlsCert, err := utils.GenerateTLSCertificate()
		if err != nil {
			return nil, err
		}
		serverTLSConfig = &tls.Config{
			Certificates: []tls.Certificate{tlsCert},
			NextProtos:   []string{ProtocolName},
		}
	}

	ctx, cancel := context.WithCancel(context.Background())

	s := &Server{
		port:                config.Port,
		tlsConfig:           serverTLSConfig,
		mtlsEnabled:         mtlsEnabled,
		logger:              log.Default(),
		ctx:                 ctx,
		cancel:              cancel,
		passiveNodeInfo:     config.PassiveNodeInfo,
		solanaRPCClient:     config.SolanaRPCClient,
		rpcURL:              config.RPCURL,
		isDryRunFailover:    config.IsDryRunFailover,
		noPostVoteCheck:     config.NoPostVoteCheck,
		hooks:               config.Hooks,
		monitorConfig:       config.MonitorConfig,
		handoffTimeout:      config.HandoffTimeout,
		handoffPollInterval: config.HandoffPollInterval,
		autoConfirm:         config.AutoConfirm,
		rollback:            config.Rollback,
	}

	if s.port == 0 {
		s.port = DefaultPort
	}
	s.listenAddr = fmt.Sprintf(":%d", s.port)

	if config.HeartbeatInterval == "" {
		config.HeartbeatInterval = DefaultHeartbeatIntervalDurationStr
	}

	if config.StreamTimeout == "" {
		config.StreamTimeout = DefaultStreamTimeoutDurationStr
	}

	var err error
	s.heartbeatInterval, err = time.ParseDuration(config.HeartbeatInterval)
	if err != nil {
		return nil, fmt.Errorf("failed to parse heartbeat interval: %v", err)
	}

	s.streamTimeout, err = time.ParseDuration(config.StreamTimeout)
	if err != nil {
		return nil, fmt.Errorf("failed to parse stream timeout: %v", err)
	}

	return s, nil
}

// Start starts the failover server
func (s *Server) Start() error {
	wrapped, err := newBasicPacketConn(fmt.Sprintf(":%d", s.port))
	if err != nil {
		return fmt.Errorf("failed to create UDP socket: %v", err)
	}
	s.transport = &quic.Transport{Conn: wrapped}

	listener, err := s.transport.Listen(
		s.tlsConfig,
		&quic.Config{
			KeepAlivePeriod: s.heartbeatInterval,
			MaxIdleTimeout:  s.streamTimeout,
		},
	)
	if err != nil {
		wrapped.Close()
		return fmt.Errorf("failed to create listener: %v", err)
	}
	s.listener = listener

	s.logger.Info(style.RenderPinkString(fmt.Sprintf("listening on port %d - run this program on the ", s.port)) +
		style.RenderActiveString("active", false) +
		style.RenderPinkString(" validator to continue"))

	defer s.cancel()
	defer wrapped.Close()
	defer s.transport.Close()
	defer s.listener.Close()
	conn, err := s.listener.Accept(s.ctx)
	if err != nil {
		return fmt.Errorf("failed to accept failover: %w", err)
	}
	s.handleConnection(conn)
	if s.failoverStream == nil {
		return fmt.Errorf("failover connection ended before handshake")
	}
	if !s.failoverStream.GetIsSuccessfullyCompleted() {
		reason := s.failoverStream.GetErrorMessage()
		if reason == "" {
			reason = "failover ended before completion"
		}
		return fmt.Errorf("%s", reason)
	}
	return nil

}

// handleConnection handles a new failover connection
func (s *Server) handleConnection(conn *quic.Conn) {
	defer func() {
		code := quic.ApplicationErrorCode(1)
		reason := "failover connection ended before terminal acknowledgement"
		if s.failoverStream != nil && s.failoverStream.message.TerminalAck {
			code = 0
			reason = "terminal result acknowledged"
		}
		_ = conn.CloseWithError(code, reason)
	}()

	s.logger.Debug("accepted new connection", "remote_addr", conn.RemoteAddr().String())

	if s.mtlsEnabled {
		tlsState := conn.ConnectionState().TLS
		if len(tlsState.PeerCertificates) > 0 {
			peer := tlsState.PeerCertificates[0]
			s.logger.Info("mTLS: client certificate verified",
				"remote_addr", conn.RemoteAddr().String(),
				"subject", peer.Subject.String(),
				"issuer", peer.Issuer.String(),
				"expires", peer.NotAfter,
			)
		}
	}

	s.activeConn = conn

	stream, err := conn.AcceptStream(s.ctx)
	if err != nil {
		s.logger.Error("failed to accept failover stream", "err", err)
		return
	}
	s.handleStream(stream)

}

// handleStream handles a new failover stream
func (s *Server) handleStream(stream *quic.Stream) {
	defer stream.Close()

	// Read the message type
	msgType := make([]byte, 1)
	if _, err := io.ReadFull(stream, msgType); err != nil {
		if err == io.EOF {
			s.logger.Debug("stream closed by peer")
			return
		}
		s.logger.Debugf("failed to read message type: %v", err)
		return
	}

	// Check wire protocol version before any gob work.
	// This gives a clear error when nodes are running incompatible versions,
	// rather than the cryptic gob type-mismatch that would otherwise surface.
	if err := readAndCheckWireVersion(stream); err != nil {
		s.logger.Error("rejecting failover stream with incompatible wire protocol", "err", err)
		return
	}

	switch msgType[0] {
	case MessageTypeFailoverInitiateRequest: // failover
		s.logger.Debug("received failover initiate request")
		s.handleFailoverStream(stream)
	default:
		s.logger.Errorf("unknown message type: %d - ignoring stream", msgType[0])
	}
}

func (s *Server) handleFailoverStream(stream *quic.Stream) {
	var dryRunHistoryPath string
	defer func() {
		if dryRunHistoryPath == "" {
			return
		}
		if err := os.Remove(dryRunHistoryPath); err != nil && !os.IsNotExist(err) {
			s.logger.Warn("failed to remove temporary dry-run vote history", "path", dryRunHistoryPath, "err", err)
		}
	}()

	// read the message and parse it into a Stream struct
	s.failoverStream = NewFailoverStream(stream)
	if s.failoverStream.Decode() != nil {
		return
	}

	// Write our wire protocol version in the server→client direction before
	// any gob encode so the client can verify compatibility symmetrically.
	if err := writeWireVersion(stream); err != nil {
		s.logger.Error("failed to write wire version to client", "err", err)
		return
	}

	// set the is dry run failover flag
	s.failoverStream.SetIsDryRunFailover(s.isDryRunFailover)
	s.failoverStream.message.VotingMonitoringEnabled = s.monitorConfig.Voting.Enabled

	// set this node's info so subsequent responses can be sent to the client with it
	s.failoverStream.SetPassiveNodeInfo(s.passiveNodeInfo)

	activeInfo := s.failoverStream.GetActiveNodeInfo()
	passiveInfo := s.failoverStream.GetPassiveNodeInfo()
	strategy := HandoffStrategyVoteHistory
	s.failoverStream.SetHandoffStrategy(strategy)
	if activeInfo.Identities.Active.PubKey() != passiveInfo.Identities.Active.PubKey() {
		s.failoverStream.SetErrorMessage("source and destination active identities differ")
		_ = s.failoverStream.Encode()
		return
	}
	for _, info := range []*NodeInfo{activeInfo, passiveInfo} {
		if info.ClientFamily != "agave" && info.ClientFamily != "jito-solana" && info.ClientFamily != "firedancer" {
			s.failoverStream.SetErrorMessage("unsupported validator client family")
			_ = s.failoverStream.Encode()
			return
		}
		if info.IsNativeFiredancer != (info.ClientFamily == "firedancer") {
			s.failoverStream.SetErrorMessage("inconsistent native Firedancer metadata")
			_ = s.failoverStream.Encode()
			return
		}
		if err := ValidateNativeVersion(info); err != nil {
			s.failoverStream.SetErrorMessage(err.Error())
			_ = s.failoverStream.Encode()
			return
		}
	}
	// Commands remain operator supplied. Render them only after both sides are
	// known, so templates can select flags for the direction and pairing.
	activeCommand, err := RenderIdentityCommand(activeInfo.SetIdentityCommandTemplate, NewCommandTemplateData(*activeInfo, *passiveInfo, *activeInfo, *passiveInfo, strategy, true, s.isDryRunFailover))
	if err != nil {
		s.failoverStream.SetErrorMessagef("failed to render active identity command: %v", err)
		_ = s.failoverStream.Encode()
		return
	}
	passiveCommand, err := RenderIdentityCommand(passiveInfo.SetIdentityCommandTemplate, NewCommandTemplateData(*passiveInfo, *activeInfo, *activeInfo, *passiveInfo, strategy, true, s.isDryRunFailover))
	if err != nil {
		s.failoverStream.SetErrorMessagef("failed to render passive identity command: %v", err)
		_ = s.failoverStream.Encode()
		return
	}
	if activeCommand != "" {
		activeInfo.SetIdentityCommand = activeCommand
	}
	for _, command := range []string{activeCommand, passiveCommand} {
		if _, err := utils.CommandArgs(command); err != nil {
			s.failoverStream.SetErrorMessagef("invalid identity command: %v", err)
			_ = s.failoverStream.Encode()
			return
		}
	}
	if passiveInfo.IsNativeFiredancer {
		if err := ValidateHistoryCommand(passiveCommand, passiveInfo.VoteHistoryImportFile); err != nil {
			s.failoverStream.SetErrorMessage(err.Error())
			_ = s.failoverStream.Encode()
			return
		}
	}
	if passiveCommand != "" {
		passiveInfo.SetIdentityCommand = passiveCommand
	}
	activeRollback, passiveRollback, err := renderNegotiatedRollbackCommands(*activeInfo, *passiveInfo, s.rollback.ToPassive.ResolvedCmd, strategy, true, s.isDryRunFailover)
	if err != nil {
		s.failoverStream.SetErrorMessagef("failed to render rollback command: %v", err)
		_ = s.failoverStream.Encode()
		return
	}
	s.failoverStream.SetRollbackCommands(activeRollback, passiveRollback)
	// The plan is rendered on the passive node, so replace its local source
	// rollback value with the exact command negotiated for the active client.
	// An empty value is intentional: in that case the active client retains its
	// own local fallback rather than receiving a server-side command.
	s.rollback.ToActive.ResolvedCmd = activeRollback
	s.rollback.ToPassive.ResolvedCmd = passiveRollback

	// ensure client and this server are using the same version of solana-validator-failover
	clientVersion := s.failoverStream.GetActiveNodeInfo().SolanaValidatorFailoverVersion
	serverVersion := pkgconstants.AppVersion

	s.logger.Debug("checking for client and server version mismatch",
		"server_version", serverVersion,
		"client_version", clientVersion,
	)

	if clientVersion != serverVersion {
		s.failoverStream.LogErrorWithSetMessagef("Server (%s) and client (%s) version mismatch", serverVersion, clientVersion)
		if err := s.failoverStream.Encode(); err != nil {
			s.logger.Error("failed to send error message to client", "err", err)
		}
		return
	}
	activeMode := s.failoverStream.GetActiveNodeInfo().Consensus
	passiveMode := s.passiveNodeInfo.Consensus
	if activeMode != ConsensusAlpenglow {
		s.failoverStream.SetErrorMessagef("active node reported unsupported consensus mode %q", activeMode)
		_ = s.failoverStream.Encode()
		return
	}
	if passiveInfo.IsNativeFiredancer {
		version, versionErr := s.solanaRPCClient.GetLocalNodeVersion()
		if versionErr != nil {
			s.failoverStream.SetErrorMessagef("cannot read native Firedancer runtime version: %v", versionErr)
			_ = s.failoverStream.Encode()
			return
		}
		passiveInfo.ClientVersionRPC = version
		if err := ValidateNativeVersion(passiveInfo); err != nil {
			s.failoverStream.SetErrorMessage(err.Error())
			_ = s.failoverStream.Encode()
			return
		}
	}
	passiveState, err := DetectConsensus(s.rpcURL)
	if err != nil {
		s.failoverStream.SetErrorMessagef("cannot detect passive node consensus: %v", err)
		_ = s.failoverStream.Encode()
		return
	}
	if passiveState.Mode == "migrating" {
		s.failoverStream.SetErrorMessage("passive node is migrating to Alpenglow; failover is disabled during migration")
		_ = s.failoverStream.Encode()
		return
	}
	if passiveState.Mode != passiveMode {
		s.failoverStream.SetErrorMessagef("passive consensus declaration %q disagrees with local RPC consensus %q", passiveMode, passiveState.Mode)
		_ = s.failoverStream.Encode()
		return
	}
	if activeMode != passiveState.Mode || (activeMode == ConsensusAlpenglow && s.failoverStream.GetActiveNodeInfo().ConsensusGenesisSlot != passiveState.GenesisSlot) {
		s.failoverStream.SetErrorMessagef("consensus mismatch: active=%s genesis=%d passive=%s genesis=%d", activeMode, s.failoverStream.GetActiveNodeInfo().ConsensusGenesisSlot, passiveState.Mode, passiveState.GenesisSlot)
		_ = s.failoverStream.Encode()
		return
	}
	passiveInfo.Consensus = passiveState.Mode
	passiveInfo.ConsensusGenesisSlot = passiveState.GenesisSlot
	// Keep the negotiated command and fresh runtime version when updating
	// local metadata; startup commands may include a different transfer choice.
	*s.passiveNodeInfo = *passiveInfo

	// Query gossip for the client by both its public IP and configured active identity.
	activeNodeInfo := s.failoverStream.GetActiveNodeInfo()
	expectedActivePubkey := activeNodeInfo.Identities.Active.PubKey()
	s.logger.Debug("querying gossip for active node",
		"public_ip", activeNodeInfo.PublicIP,
		"pubkey", expectedActivePubkey,
	)
	gossipActiveNode, err := s.solanaRPCClient.NodeFromIPWithExpectedPubkey(activeNodeInfo.PublicIP, expectedActivePubkey)
	if err != nil {
		s.failoverStream.LogErrorWithSetMessagef("Failed to validate active node: %v", err)
		if s.failoverStream.Encode() != nil {
			return
		}
		return
	}

	// Ensure the failover request comes from the configured active node.
	if err := validateActiveGossipIdentity(gossipActiveNode.IP(), gossipActiveNode.PubKey(), activeNodeInfo.PublicIP, expectedActivePubkey); err != nil {
		s.failoverStream.LogErrorWithSetMessagef("Failed to validate active node: %v", err)
		if s.failoverStream.Encode() != nil {
			return
		}
		return
	}

	s.failoverStream.message.VotingMonitoringEnabled = s.monitorConfig.Voting.Enabled
	if s.monitorConfig.Voting.Enabled && !s.isDryRunFailover {
		if activeInfo.VoteAccount != "" && passiveInfo.VoteAccount != "" && activeInfo.VoteAccount != passiveInfo.VoteAccount {
			s.failoverStream.SetErrorMessage("source and destination configured vote accounts differ")
			_ = s.failoverStream.Encode()
			return
		}
		configured := passiveInfo.VoteAccount
		if configured == "" {
			configured = activeInfo.VoteAccount
		}
		ctx, cancel := context.WithTimeout(s.ctx, handoffTimeout(s.handoffTimeout))
		account, err := s.solanaRPCClient.ResolveVoteAccount(ctx, expectedActivePubkey, configured)
		cancel()
		if err != nil || account == nil {
			s.failoverStream.SetErrorMessagef("cannot resolve voting account before handover: %v", err)
			_ = s.failoverStream.Encode()
			return
		}
		passiveInfo.VoteAccount = account.VotePubkey.String()
		s.passiveNodeInfo.VoteAccount = passiveInfo.VoteAccount
	}
	// confirm the failover with the user
	// Get RPC URLs from the messages passed between client and server
	activeRPCURL := s.failoverStream.GetActiveNodeInfo().RPCAddress
	passiveRPCURL := s.failoverStream.GetPassiveNodeInfo().RPCAddress

	// Abort if rollback is enabled on one side but not the other.
	// Partial rollback is worse than no rollback — one node reverts while the other stays passive.
	clientRollback := s.failoverStream.GetActiveRollbackEnabled()
	serverRollback := s.rollback.Enabled
	if serverRollback != clientRollback {
		var msg string
		if serverRollback {
			msg = "rollback mismatch: this node has rollback.enabled=true but the active node does not"
		} else {
			msg = "rollback mismatch: the active node has rollback.enabled=true but this node does not"
		}
		msg += " — both nodes must have rollback identically configured; fix the config and retry"
		s.failoverStream.SetErrorMessage(msg)
		if encodeErr := s.failoverStream.Encode(); encodeErr != nil {
			s.logger.Error("failed to send error message to client", "err", encodeErr)
		}
		return
	}

	s.logger.Infof("%s connected from %s - failover plan:", s.failoverStream.GetActiveNodeInfo().Hostname, s.activeConn.RemoteAddr())

	skipPostVoteCheck := s.monitorConfig.Voting.Enabled && s.noPostVoteCheck
	postHandoffVotingEnabled := s.monitorConfig.Voting.Enabled && !skipPostVoteCheck
	if err := s.failoverStream.ConfirmFailover(s.hooks, s.rollback, activeRPCURL, passiveRPCURL, s.autoConfirm, postHandoffVotingEnabled); err != nil {
		s.logger.Error("failover cancelled", "err", err)

		// Send error message to client before exiting
		s.failoverStream.SetErrorMessagef("server cancelled failover: %v", err)
		if encodeErr := s.failoverStream.Encode(); encodeErr != nil {
			s.logger.Error("failed to send error message to client", "err", encodeErr)
		}

		return
	}

	path := passiveInfo.VoteHistoryFile
	if passiveInfo.IsNativeFiredancer {
		path = passiveInfo.VoteHistoryImportFile
	}
	if passiveInfo.IsNativeFiredancer {
		if err := validateHistoryDirectories(path, passiveInfo.VoteHistoryFile); err != nil {
			s.failoverStream.SetErrorMessagef("invalid Firedancer history directories: %v", err)
			_ = s.failoverStream.Encode()
			return
		}
	}
	if err := prepareHistoryDestination(path, passiveInfo.IsNativeFiredancer, s.isDryRunFailover, s.logger); err != nil {
		s.failoverStream.SetErrorMessagef("cannot prepare vote history destination: %v", err)
		_ = s.failoverStream.Encode()
		return
	}
	if err := preflightStateDestination(path, 1); err != nil {
		s.failoverStream.SetErrorMessagef("cannot receive vote history: %v", err)
		_ = s.failoverStream.Encode()
		return
	}
	if s.isDryRunFailover {
		dryRunHistoryPath, err = createDryRunHistoryDestination(path)
		if err != nil {
			s.failoverStream.SetErrorMessagef("cannot prepare temporary dry-run vote history destination: %v", err)
			_ = s.failoverStream.Encode()
			return
		}
	}

	// The local and peer consensus states were verified during the handshake.
	// Continue with that result without querying RPC again before identity changes.
	s.failoverStream.SetCanProceed(true)
	if s.failoverStream.Encode() != nil {
		return
	}

	s.logger.Infof("waiting for %s to begin handover; the active peer may be waiting for a safe gap in its leader schedule", activeNodeInfo.Hostname)
	if err := s.failoverStream.Decode(); err != nil {
		s.logger.Error("failed to receive source demotion acknowledgement", "err", err)
		return
	}
	// Incoming frames carry timing metadata, not authority to change the
	// destination command, history paths, or negotiated transfer choice.
	s.failoverStream.SetPassiveNodeInfo(s.passiveNodeInfo)
	s.failoverStream.SetIsDryRunFailover(s.isDryRunFailover)
	s.failoverStream.message.VotingMonitoringEnabled = s.monitorConfig.Voting.Enabled
	s.failoverStream.SetHandoffStrategy(HandoffStrategyVoteHistory)
	if s.failoverStream.GetHandoffAborted() {
		s.failoverStream.SetRollbackRequired(true)
		s.sendTerminalResult(stream)
		return
	}
	if s.isDryRunFailover {
		s.logger.Infof("dry run: receiving current vote-history snapshot from %s into a temporary file", activeNodeInfo.Hostname)
	} else {
		s.logger.Infof("waiting for vote history from %s", activeNodeInfo.Hostname)
	}
	path = passiveInfo.VoteHistoryFile
	if passiveInfo.IsNativeFiredancer {
		path = passiveInfo.VoteHistoryImportFile
	}
	if s.isDryRunFailover {
		path = dryRunHistoryPath
	}
	limit := HistoryMaxSize
	if err := s.failoverStream.receiveStateFileLimited(path, limit); err != nil {
		s.failoverStream.SetErrorMessagef("vote-history transfer failed before activation: %v", err)
		s.failoverStream.SetRollbackRequired(true)
		_ = s.failoverStream.Encode()
		return
	}
	if err := s.failoverStream.Decode(); err != nil {
		s.logger.Error("failed to receive transfer metadata", "err", err)
		return
	}
	s.failoverStream.SetPassiveNodeInfo(s.passiveNodeInfo)
	s.failoverStream.SetIsDryRunFailover(s.isDryRunFailover)
	s.failoverStream.message.VotingMonitoringEnabled = s.monitorConfig.Voting.Enabled
	s.failoverStream.SetHandoffStrategy(HandoffStrategyVoteHistory)
	s.failoverStream.SetPassiveNodeSyncVoteHistoryEndTime()

	if s.failoverStream.GetHandoffAborted() {
		s.failoverStream.SetRollbackRequired(true)
		s.sendTerminalResult(stream)
		return
	}

	historyPath := passiveInfo.HistoryDestinationFile()
	if s.isDryRunFailover {
		historyPath = dryRunHistoryPath
	}
	historyWatermark, historyErr := ReadHistoryWatermark(historyPath, activeInfo.Identities.Active.PubKey())
	if historyErr != nil {
		s.failoverStream.SetErrorMessagef("invalid transferred Alpenglow history: %v", historyErr)
		s.failoverStream.SetRollbackRequired(true)
		_ = s.failoverStream.Encode()
		return
	}
	// run pre hooks when passive
	err = s.hooks.RunPreWhenPassive(s.getHookEnvMap(hookEnvMapParams{
		isDryRunFailover: s.isDryRunFailover,
		isPreFailover:    true,
	}))
	if err != nil {
		s.failoverStream.SetRollbackRequired(true)
		s.failoverStream.SetErrorMessagef("server failed to run its pre-failover hooks: %v", err)
		if encodeErr := s.failoverStream.Encode(); encodeErr != nil {
			s.logger.Error("failed to send error message to client", "err", encodeErr)
		}
		s.logger.Error("failed to run pre hooks when passive", "err", err)
		return
	}

	// set identity to active
	dryRunPrefix := ""
	if s.isDryRunFailover {
		dryRunPrefix = style.RenderLightGreyString("(dry run)") + " "
	}
	s.logger.Info(dryRunPrefix +
		style.RenderPinkString("changing to ") +
		style.RenderActiveString(constants.NodeRoleActive, false) +
		style.RenderPinkString(" identity"))

	s.failoverStream.SetPassiveNodeSetIdentityStartTime()

	err = utils.RunIdentityCommand(s.failoverStream.GetPassiveNodeInfo().SetIdentityCommand, s.isDryRunFailover, s.logger.GetLevel() <= log.DebugLevel)
	if err != nil {
		s.logger.Error(fmt.Sprintf("failed to set identity to active with command: %s", s.failoverStream.GetPassiveNodeInfo().SetIdentityCommand), "err", err)
		// Activation may have signed votes even if the command failed. Reusing
		// the source history after that attempt cannot prove a safe rollback.
		if s.rollback.Enabled {
			if rollbackErr := RunRollbackToPassive(s.rollback, s.getHookEnvMap(hookEnvMapParams{isDryRunFailover: s.isDryRunFailover, isPostFailover: true}), s.isDryRunFailover, s.logger); rollbackErr != nil {
				s.logger.Error("destination demotion failed", "err", rollbackErr)
			}
		}
		s.failoverStream.SetErrorMessagef("destination activation failed; source reactivation requires manual recovery: %v", err)
		_ = s.failoverStream.Encode()
		return
	}

	s.failoverStream.SetPassiveNodeSetIdentityEndTime()

	// get the current slot and record it - sometimes rpc will be a slot behind, if so, assume same-slot
	failoverEndSlot, err := s.solanaRPCClient.GetCurrentSlot()
	if err != nil {
		s.logger.Warn("failed to get current slot", "err", err)
		err = nil
	} else if failoverEndSlot < s.failoverStream.GetFailoverStartSlot() {
		s.failoverStream.SetFailoverEndSlot(s.failoverStream.GetFailoverStartSlot())
	} else {
		s.failoverStream.SetFailoverEndSlot(failoverEndSlot)
	}

	if !s.isDryRunFailover {
		identityCtx, identityCancel := context.WithTimeout(s.ctx, handoffTimeout(s.handoffTimeout))
		identityErr := waitForLocalIdentity(identityCtx, s.solanaRPCClient, s.failoverStream.GetPassiveNodeInfo().Identities.Active.PubKey(), s.handoffPollInterval)
		identityCancel()
		if identityErr != nil {
			s.failoverStream.SetErrorMessagef("destination identity command completed without activating the expected identity: %v", identityErr)
			_ = s.failoverStream.Encode()
			s.logger.Error("handoff quarantined after destination activation attempt", "err", identityErr)
			return
		}
	}

	// run post hooks when active
	s.hooks.RunPostWhenActive(s.getHookEnvMap(hookEnvMapParams{
		isDryRunFailover: s.isDryRunFailover,
		isPostFailover:   true,
	}))

	if !s.isDryRunFailover {
		s.confirmGossipNodesPostFailover()
	}

	if s.isDryRunFailover {
		s.failoverStream.message.Voting = VotingResult{Status: "dry-run"}
	} else if skipPostVoteCheck {
		s.failoverStream.message.Voting = VotingResult{Status: "skipped", VoteAccount: passiveInfo.VoteAccount, Watermark: historyWatermark}
	} else {
		s.failoverStream.message.Voting, err = verifyVoting(s.ctx, s.solanaRPCClient, expectedActivePubkey, passiveInfo.VoteAccount, historyWatermark, s.monitorConfig.Voting)
		if err != nil {
			s.failoverStream.SetErrorMessagef("identity handover completed; voting unverified: %v", err)
		}
	}
	s.failoverStream.SetIsSuccessfullyCompleted(err == nil)
	s.failoverStream.message.TerminalResult = true
	summaryData := s.failoverStream.BuildSummaryData()
	rendered, renderErr := RenderFailoverSummary(summaryData)
	if renderErr != nil {
		s.logger.Error("failed to render failover summary", "err", renderErr)
	} else {
		fmt.Println(style.RenderMessageString(strings.TrimLeft(rendered, "\n")))
	}
	s.sendTerminalResult(stream)
}

// sendTerminalResult keeps the connection open until the peer consumes the final
// outcome, including source aborts before destination activation.
func (s *Server) sendTerminalResult(stream *quic.Stream) {
	s.failoverStream.message.TerminalResult = true
	s.failoverStream.message.TerminalAck = false
	if err := s.failoverStream.Encode(); err != nil {
		s.failoverStream.SetIsSuccessfullyCompleted(false)
		s.failoverStream.SetErrorMessagef("cannot send terminal result: %v", err)
		return
	}
	// Wait for delivery acknowledgement before closing the connection. A transport
	// close can otherwise discard a final error/success frame still in flight.
	_ = stream.SetReadDeadline(time.Now().Add(5 * time.Second))
	expected := s.failoverStream.message
	if ackErr := s.failoverStream.Decode(); ackErr != nil || !s.failoverStream.message.TerminalAck {
		expected.IsSuccessfullyCompleted = false
		expected.ErrorMessage = "terminal result acknowledgement failed"
	} else {
		expected.TerminalAck = true
	}
	s.failoverStream.message = expected

}

func renderNegotiatedRollbackCommands(activeInfo, passiveInfo NodeInfo, passiveFallback, strategy string, transferHistory, dryRun bool) (string, string, error) {
	activeRollback := ""
	passiveRollback := passiveFallback
	// Rollback to active uses the original source history, while destination
	// activation imports the history received over the failover stream.
	activeData := NewCommandTemplateData(activeInfo, passiveInfo, activeInfo, passiveInfo, strategy, transferHistory, dryRun)
	activeData.VoteHistoryImportFile = activeInfo.OutgoingHistoryFile(dryRun)
	passiveData := NewCommandTemplateData(passiveInfo, activeInfo, activeInfo, passiveInfo, strategy, transferHistory, dryRun)
	if activeInfo.RollbackToActiveCommandTemplate != "" {
		var err error
		activeRollback, err = RenderIdentityCommand(activeInfo.RollbackToActiveCommandTemplate, activeData)
		if err != nil {
			return "", "", err
		}
	} else if activeInfo.SetIdentityActiveCommandTemplate != "" {
		var err error
		activeRollback, err = RenderIdentityCommand(activeInfo.SetIdentityActiveCommandTemplate, activeData)
		if err != nil {
			return "", "", err
		}
	}
	if passiveInfo.RollbackToPassiveCommandTemplate != "" {
		var err error
		passiveRollback, err = RenderIdentityCommand(passiveInfo.RollbackToPassiveCommandTemplate, passiveData)
		if err != nil {
			return "", "", err
		}
	} else if passiveInfo.SetIdentityPassiveCommandTemplate != "" {
		var err error
		passiveRollback, err = RenderIdentityCommand(passiveInfo.SetIdentityPassiveCommandTemplate, passiveData)
		if err != nil {
			return "", "", err
		}
	}
	if transferHistory && activeInfo.IsNativeFiredancer {
		if err := ValidateHistoryCommand(activeRollback, activeInfo.OutgoingHistoryFile(dryRun)); err != nil {
			return "", "", fmt.Errorf("source rollback: %w", err)
		}
	}
	return activeRollback, passiveRollback, nil
}

func validateActiveGossipIdentity(actualIP, actualPubkey, expectedIP, expectedPubkey string) error {
	if actualIP != expectedIP {
		return fmt.Errorf("active node IP %s does not match expected IP %s", actualIP, expectedIP)
	}
	if actualPubkey != expectedPubkey {
		return fmt.Errorf(
			"active node pubkey %s at IP %s does not match expected pubkey %s",
			actualPubkey,
			actualIP,
			expectedPubkey,
		)
	}
	return nil
}

// confirmGossipNodesPostFailover confirms that the gossip nodes have switched roles post-failover
func (s *Server) confirmGossipNodesPostFailover() {
	var (
		solanaActiveNode                        *solana.Node
		solanaPassiveNode                       *solana.Node
		err                                     error
		isActiveNodeKeySwitchReflectedInGossip  bool
		isPassiveNodeKeySwitchReflectedInGossip bool
	)

	sp := spinner.New().Title(style.RenderPinkString("confirming gossip nodes switched roles..."))
	sp.ActionWithErr(func(ctx context.Context) error {
		maxRetries := 5
		retryCount := 0
		// it can take a few seconds for gossip to update so try to refresh gossip identities a few times before claiming error
		for retryCount < maxRetries {
			retryDelay := time.Duration(1<<(retryCount+1)) * time.Second
			retryCount++
			hasRetriesLeft := retryCount < maxRetries

			// active node is now the old passive node — prefer the expected pubkey to handle
			// dual CRDS entries that briefly coexist during a gossip identity transition
			solanaActiveNode, err = s.solanaRPCClient.NodeFromIPWithExpectedPubkey(
				s.failoverStream.GetPassiveNodeInfo().PublicIP,
				s.failoverStream.GetPassiveNodeInfo().Identities.Active.PubKey(),
			)
			if err != nil && hasRetriesLeft {
				sp.Title(style.RenderWarningStringf("(attempt %d of %d) failed to refresh active node info from gossip - retrying", retryCount, maxRetries))
				time.Sleep(retryDelay)
				continue
			}
			if err != nil && !hasRetriesLeft {
				sp.Title(style.RenderErrorStringf("(attempt %d of %d) failed to refresh active node info from gossip - giving up", retryCount, maxRetries))
				s.logger.Error(fmt.Sprintf("(attempt %d of %d) failed to refresh active node info from gossip - giving up", retryCount, maxRetries), "err", err)
				return fmt.Errorf("(attempt %d of %d) failed to refresh active node info from gossip - giving up", retryCount, maxRetries)
			}

			// passive node is now the old active node — prefer the expected pubkey for the same reason
			solanaPassiveNode, err = s.solanaRPCClient.NodeFromIPWithExpectedPubkey(
				s.failoverStream.GetActiveNodeInfo().PublicIP,
				s.failoverStream.GetActiveNodeInfo().Identities.Passive.PubKey(),
			)
			if err != nil && hasRetriesLeft {
				sp.Title(style.RenderWarningStringf("(attempt %d of %d) failed to refresh fetch passive node info - retrying", retryCount, maxRetries))
				time.Sleep(retryDelay)
				continue
			}
			if err != nil && !hasRetriesLeft {
				sp.Title(style.RenderErrorStringf("(attempt %d of %d) failed to refresh fetch passive node info - giving up", retryCount, maxRetries))
				return fmt.Errorf("(attempt %d of %d) failed to refresh fetch passive node info - giving up", retryCount, maxRetries)
			}

			// check the gossip pubkeys switched
			isActiveNodeKeySwitchReflectedInGossip = solanaActiveNode.PubKey() == s.failoverStream.GetPassiveNodeInfo().Identities.Active.PubKey()
			isPassiveNodeKeySwitchReflectedInGossip = solanaPassiveNode.PubKey() == s.failoverStream.GetActiveNodeInfo().Identities.Passive.PubKey()

			// if the active node key is not reflected in gossip, query gossip again
			if !isActiveNodeKeySwitchReflectedInGossip && hasRetriesLeft {
				sp.Title(style.RenderWarningStringf("(attempt %d of %d) gossip active node %s pubkey does not match expected pubkey: %s != %s - retrying in %s",
					retryCount,
					maxRetries,
					solanaActiveNode.IP(),
					solanaActiveNode.PubKey(),
					s.failoverStream.GetPassiveNodeInfo().Identities.Active.PubKey(),
					retryDelay,
				))
				time.Sleep(retryDelay)
				continue
			}

			// if the active node key is not reflected in gossip after retries show error and exit
			if !isActiveNodeKeySwitchReflectedInGossip && !hasRetriesLeft {
				sp.Title(style.RenderErrorStringf("gossip active node %s pubkey does not match expected pubkey: %s != %s - after %d retries",
					solanaActiveNode.IP(),
					solanaActiveNode.PubKey(),
					s.failoverStream.GetPassiveNodeInfo().Identities.Active.PubKey(),
					retryCount,
				))
				return fmt.Errorf("gossip active node %s pubkey does not match expected pubkey: %s != %s - after %d retries",
					solanaActiveNode.IP(),
					solanaActiveNode.PubKey(),
					s.failoverStream.GetPassiveNodeInfo().Identities.Active.PubKey(),
					retryCount,
				)
			}

			// if the passive node key is not reflected in gossip, query gossip again
			if !isPassiveNodeKeySwitchReflectedInGossip && hasRetriesLeft {
				sp.Title(style.RenderWarningStringf("(attempt %d of %d) gossip passive node %s pubkey does not match expected pubkey: %s != %s - retrying in %s",
					retryCount,
					maxRetries,
					solanaPassiveNode.IP(),
					solanaPassiveNode.PubKey(),
					s.failoverStream.GetActiveNodeInfo().Identities.Passive.PubKey(),
					retryDelay,
				))
				time.Sleep(retryDelay)
				continue
			}

			// if the passive node key is not reflected in gossip after retries show error
			if !isPassiveNodeKeySwitchReflectedInGossip && !hasRetriesLeft {
				sp.Title(style.RenderErrorStringf("gossip passive node %s pubkey does not match expected pubkey: %s != %s - after %d retries",
					solanaPassiveNode.IP(),
					solanaPassiveNode.PubKey(),
					s.failoverStream.GetActiveNodeInfo().Identities.Passive.PubKey(),
					retryCount,
				))
				return fmt.Errorf("gossip passive node %s pubkey does not match expected pubkey: %s != %s - after %d retries",
					solanaPassiveNode.IP(),
					solanaPassiveNode.PubKey(),
					s.failoverStream.GetActiveNodeInfo().Identities.Passive.PubKey(),
					retryCount,
				)
			}
		}

		return nil
	})

	err = sp.Run()
	if err != nil {
		s.logger.Error("failed to confirm gossip nodes switched roles - potentially serious shit - investigate immediately", "err", err)
	}

	if isActiveNodeKeySwitchReflectedInGossip && isPassiveNodeKeySwitchReflectedInGossip {
		s.logger.Info("gossip confirms nodes switched roles successfully")
	} else {
		s.logger.Error("gossip does not confirm role switch")
	}
}

// getEnvMap returns a map of environment variables to pass to the hooks
func (s *Server) getHookEnvMap(params hookEnvMapParams) (envMap map[string]string) {
	envMap = map[string]string{}

	envMap["IS_DRY_RUN_FAILOVER"] = fmt.Sprintf("%t", params.isDryRunFailover)

	// this node is passive
	if params.isPreFailover {
		envMap["THIS_NODE_ROLE"] = constants.NodeRolePassive
		envMap["PEER_NODE_ROLE"] = constants.NodeRoleActive
	}

	// only show switch to active
	if params.isPostFailover {
		envMap["THIS_NODE_ROLE"] = constants.NodeRoleActive
		envMap["PEER_NODE_ROLE"] = constants.NodeRolePassive
	}

	// this node is passive
	envMap["THIS_NODE_NAME"] = s.passiveNodeInfo.Hostname
	envMap["THIS_NODE_PUBLIC_IP"] = s.passiveNodeInfo.PublicIP
	envMap["THIS_NODE_ACTIVE_IDENTITY_PUBKEY"] = s.passiveNodeInfo.Identities.Active.PubKey()
	envMap["THIS_NODE_ACTIVE_IDENTITY_KEYPAIR_FILE"] = s.passiveNodeInfo.Identities.Active.KeyFile
	envMap["THIS_NODE_PASSIVE_IDENTITY_PUBKEY"] = s.passiveNodeInfo.Identities.Passive.PubKey()
	envMap["THIS_NODE_PASSIVE_IDENTITY_KEYPAIR_FILE"] = s.passiveNodeInfo.Identities.Passive.KeyFile
	envMap["THIS_NODE_CLIENT_VERSION"] = s.passiveNodeInfo.ClientVersion
	envMap["THIS_NODE_CLIENT_VERSION_LOCAL_RPC"] = s.passiveNodeInfo.ClientVersionRPC
	envMap["THIS_NODE_RPC_ADDRESS"] = s.rpcURL

	// peer node is active
	envMap["PEER_NODE_NAME"] = s.failoverStream.GetActiveNodeInfo().Hostname
	envMap["PEER_NODE_PUBLIC_IP"] = s.failoverStream.GetActiveNodeInfo().PublicIP
	envMap["PEER_NODE_ACTIVE_IDENTITY_PUBKEY"] = s.failoverStream.GetActiveNodeInfo().Identities.Active.PubKey()
	envMap["PEER_NODE_PASSIVE_IDENTITY_PUBKEY"] = s.failoverStream.GetActiveNodeInfo().Identities.Passive.PubKey()
	envMap["PEER_NODE_CLIENT_VERSION"] = s.failoverStream.GetActiveNodeInfo().ClientVersion
	envMap["PEER_NODE_CLIENT_VERSION_LOCAL_RPC"] = s.failoverStream.GetActiveNodeInfo().ClientVersionRPC
	AddHandoffTemplateEnv(envMap, *s.failoverStream.GetActiveNodeInfo(), *s.passiveNodeInfo, *s.passiveNodeInfo, *s.failoverStream.GetActiveNodeInfo(), s.failoverStream.GetHandoffStrategy(), s.failoverStream.GetVoteHistoryWillBeTransferred())

	return
}
