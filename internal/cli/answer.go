package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	cryptoRand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/safetext"
	"github.com/obstalabs/hivebus/internal/store"
	"github.com/spf13/cobra"
)

// WO-95: answer loop timings, size limits and fixed answer codes
const (
	defaultAnswerPollInterval      = 500 * time.Millisecond
	defaultAnswerHeartbeatInterval = 15 * time.Second
	defaultAnswerLeaseDuration     = 2 * time.Minute
	defaultAnswerTTL               = 30 * time.Second
	answerMaxPayloadBytes          = 8192 // WO-95: repo cards must stay bounded and fresh.
	answerRandomTokenBytes         = 16
	answerPublicKeyFileMode        = 0o644 // WO-108: public keys are non-secret local discovery material.
	answerPublicKeyDirMode         = 0o755 // WO-108: create missing key-file parents for dogfood startup.
	answerTrustClassToolAsserted   = "tool_asserted"
	answerUnsupportedQueryClass    = "unsupported_query_class"
	answerRepoStatusUnavailable    = "repo_status_unavailable"
)

// WO-95: clock and randomness can be replaced, so tests are repeatable
var (
	answerNow                      = func() time.Time { return time.Now().UTC() }
	answerRandomReader             = io.Reader(cryptoRand.Reader)
	answerHTTPClient   askHTTPDoer = plainClient
)

// WO-95: the settings of one answerer run
type answerOptions struct {
	agentID           string
	serverURL         string
	sessionID         string
	installationID    string
	project           string
	repoPath          string
	pollInterval      time.Duration
	heartbeatInterval time.Duration
	leaseDuration     time.Duration
	answerTTL         time.Duration
	operatorToken     string
	workerToken       string
	insecure          bool
	signingKey        string
	publicKeyFile     string // WO-108: publish the answer verification key for local ask.
	printPublicKey    bool   // WO-108: deterministic key discovery without entering the loop.
	leaseID           string
	workOrder         string
}

// WO-95: tells the operator which key and session the answerer uses
type answerStartupOutput struct {
	Status          string `json:"status"`
	AgentID         string `json:"agent_id"`
	SessionID       string `json:"session_id"`
	ParticipantID   string `json:"participant_id"`
	AnswerPublicKey string `json:"answer_public_key"`
}

// WO-95: the inbox as the answerer reads it
type answerInboxResponse struct {
	Status   string                     `json:"status"`
	Messages []answerAgentMessageRecord `json:"messages"`
}

// WO-95: one inbox entry
type answerAgentMessageRecord struct {
	Message answerAgentMessage `json:"message"`
}

// WO-95: the message fields an answer needs
type answerAgentMessage struct {
	MessageID           string `json:"message_id"`
	SenderSessionID     string `json:"sender_session_id"`
	SenderParticipantID string `json:"sender_participant_id"`
	TargetParticipantID string `json:"target_participant_id"`
	Body                string `json:"body"`
}

// WO-95: the reply as sent through the message API
type answerSendAgentMessageRequest struct {
	MessageID           string `json:"message_id"`
	SenderSessionID     string `json:"sender_session_id"`
	SenderParticipantID string `json:"sender_participant_id"`
	TargetParticipantID string `json:"target_participant_id"`
	Body                string `json:"body"`
	TTLSeconds          int    `json:"ttl_seconds,omitempty"`
}

// WO-95: the status part of a server reply
type answerStatusResponse struct {
	Status  string          `json:"status"`
	Message json.RawMessage `json:"message,omitempty"`
}

// WO-95: the server calls the answer loop needs, replaceable in tests
type answerTransport interface {
	RegisterSession(context.Context, model.AgentSessionPayload) error
	HeartbeatSession(context.Context, model.AgentSessionPayload) error
	FetchInbox(context.Context, string) ([]answerAgentMessageRecord, error)
	SendAnswer(context.Context, answerSendAgentMessageRequest) error
	DeliverMessage(context.Context, string, string) error
}

// WO-95: where repository facts come from
type repoStatusResolver interface {
	ResolveRepoStatus(context.Context, repoStatusRequest) (repoStatusFacts, error)
}

// WO-95: which repository the answerer may describe
type repoStatusRequest struct {
	AgentID   string
	Project   string
	RepoPath  string
	LeaseID   string
	WorkOrder string
}

// WO-95: repository facts an answer may report
type repoStatusFacts struct {
	AgentID           string `json:"agent_id"`
	Project           string `json:"project"`
	RepoID            string `json:"repo_id"` // WO-119: bind the signed card to the addressed worktree.
	CanonicalRepoPath string `json:"canonical_repo_path"`
	Remote            string `json:"remote"`
	Branch            string `json:"branch"`
	HeadShort         string `json:"head_short"`
	HeadFull          string `json:"head_full"`
	AbsoluteGitDir    string `json:"absolute_git_dir"` // WO-119: signature must cover the observed .git directory.
	GitDirDev         uint64 `json:"git_dir_dev"`      // WO-119: inode fingerprint catches same-path checkout drift.
	GitDirIno         uint64 `json:"git_dir_ino"`      // WO-119: inode fingerprint catches same-path checkout drift.
	WorktreeRole      string `json:"worktree_role"`
	LeaseID           string `json:"lease,omitempty"`
	WorkOrder         string `json:"wo,omitempty"`
}

// WO-95: the signed body of a repository status answer
type repoStatusAnswerPayload struct {
	QuestionType      string `json:"question_type"`
	ReadOnly          bool   `json:"read_only"`
	TrustClass        string `json:"trust_class"`
	AgentID           string `json:"agent_id"`
	Project           string `json:"project"`
	RepoID            string `json:"repo_id"` // WO-119: verifier compares this to the addressed repo.
	CanonicalRepoPath string `json:"canonical_repo_path"`
	Remote            string `json:"remote"`
	Branch            string `json:"branch"`
	GitHeadSHA        string `json:"git_head_sha"`
	Head              struct {
		Short string `json:"short"`
		Full  string `json:"full"`
	} `json:"head"`
	AbsoluteGitDir string    `json:"absolute_git_dir"` // WO-119: signed observation context, not registration metadata.
	GitDirDev      uint64    `json:"git_dir_dev"`
	GitDirIno      uint64    `json:"git_dir_ino"`
	WorktreeRole   string    `json:"worktree_role"`
	LeaseID        string    `json:"lease,omitempty"`
	WorkOrder      string    `json:"wo,omitempty"`
	ObservedAt     time.Time `json:"observed_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	Nonce          string    `json:"nonce"`
}

// WO-95: refusal payload for questions it does not answer
type unsupportedAnswerPayload struct {
	UnsupportedQueryClass string    `json:"unsupported_query_class"`
	QuestionType          string    `json:"question_type"`
	ReadOnly              bool      `json:"read_only"`
	AnsweredBy            string    `json:"answered_by"`
	ObservedAt            time.Time `json:"observed_at"`
	ExpiresAt             time.Time `json:"expires_at"`
	Nonce                 string    `json:"nonce"`
}

// WO-95: one long-running answer loop and its state
type answerRunner struct {
	options    answerOptions
	transport  answerTransport
	resolver   repoStatusResolver
	privateKey ed25519.PrivateKey
	publicKey  ed25519.PublicKey
	random     io.Reader
	now        func() time.Time
	logs       io.Writer
	answered   map[string]struct{}
	// WO-481@v1: when the session's lease was last renewed
	lastHeartbeat time.Time
}

// WO-95: the answer loop's calls to a hivebus server
type answerHTTPTransport struct {
	baseURL       string
	operatorToken string
	workerToken   string
	client        askHTTPDoer
}

// WO-95: reads repository facts from git
type gitRepoStatusResolver struct {
	runGit func(context.Context, string, ...string) (string, error)
	// WO-481@v1: how long reading the repository may take; answerRepositoryTimeLimit when zero
	timeLimit time.Duration
}

// WO-95: runs a warm agent that answers read-only queries
func newAnswerCommand() *cobra.Command {
	options := answerOptions{
		pollInterval:      defaultAnswerPollInterval,
		heartbeatInterval: defaultAnswerHeartbeatInterval,
		leaseDuration:     defaultAnswerLeaseDuration,
		answerTTL:         defaultAnswerTTL,
		installationID:    "local",
	}

	cmd := &cobra.Command{
		Use:   "answer --agent <id> --server <url>",
		Short: "Run a conservative signed answerer loop",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if options.printPublicKey && strings.TrimSpace(options.signingKey) == "" {
				cmd.SilenceUsage = true // WO-112: missing-key print mode must not write usage or a random key to stdout.
			}
			return runAnswer(
				cmd.Context(),
				cmd.OutOrStdout(),
				cmd.ErrOrStderr(),
				options,
				answerRuntimeDeps{
					client: answerHTTPClient,
					random: answerRandomReader,
					now:    answerNow,
				},
			)
		},
	}

	cmd.Flags().StringVar(&options.agentID, "agent", "", "answering agent identity")
	cmd.Flags().StringVar(&options.serverURL, "server", "", "hivebus server URL")
	cmd.Flags().StringVar(&options.sessionID, "session-id", "", "runtime session ID")
	cmd.Flags().StringVar(&options.installationID, "installation-id", "local", "installation identity")
	cmd.Flags().StringVar(&options.project, "project", "", "project label for repo_status answers")
	cmd.Flags().StringVar(&options.repoPath, "repo", "", "repository path for repo_status answers")
	cmd.Flags().DurationVar(&options.pollInterval, "poll-interval", defaultAnswerPollInterval, "inbox poll interval")
	cmd.Flags().DurationVar(&options.heartbeatInterval, "heartbeat-interval", defaultAnswerHeartbeatInterval, "heartbeat interval")
	cmd.Flags().DurationVar(&options.leaseDuration, "lease-duration", defaultAnswerLeaseDuration, "session lease duration")
	cmd.Flags().DurationVar(&options.answerTTL, "answer-ttl", defaultAnswerTTL, "signed answer freshness window")
	cmd.Flags().StringVar(&options.operatorToken, "operator-token", "", "operator auth token for answer send")
	cmd.Flags().StringVar(&options.workerToken, "worker-token", "", "worker auth token for register, heartbeat, inbox, and deliver")
	cmd.Flags().BoolVar(&options.insecure, "insecure", false, "allow tokenless answerer calls against a serve --auth-disabled server")
	cmd.Flags().StringVar(&options.signingKey, "signing-key", "", "base64 ed25519 private key or seed for answer signatures")
	cmd.Flags().StringVar(&options.publicKeyFile, "public-key-file", "", "path to write the base64 ed25519 answer public key")     // WO-108: file plumbing only, no registry.
	cmd.Flags().BoolVar(&options.printPublicKey, "print-public-key", false, "print the base64 ed25519 answer public key and exit") // WO-108: stdout-only discovery mode.
	cmd.Flags().StringVar(&options.leaseID, "lease", "", "optional lease provenance for repo_status answers")
	cmd.Flags().StringVar(&options.workOrder, "wo", "", "optional work-order provenance for repo_status answers")

	return cmd
}

// WO-95: injectable client, clock and randomness
type answerRuntimeDeps struct {
	client askHTTPDoer
	random io.Reader
	now    func() time.Time
}

// WO-95: validates flags, prepares the key and starts the answer loop
func runAnswer(
	ctx context.Context,
	out io.Writer,
	logs io.Writer,
	options answerOptions,
	deps answerRuntimeDeps,
) error {
	options.normalize()
	if options.printPublicKey {
		if strings.TrimSpace(options.signingKey) == "" {
			return errors.New("--signing-key is required with --print-public-key") // WO-112: avoid printing a random key that no answerer can reuse.
		}
		publicKey, _, err := answerSigningKey(options.signingKey, deps.randomReader())
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, answerPublicKeyString(publicKey))
		return err
	}
	if options.repoPath == "" {
		repoPath, err := os.Getwd()
		if err != nil {
			return err
		}
		options.repoPath = repoPath
	}
	if options.project == "" {
		options.project = filepath.Base(options.repoPath)
	}
	if options.sessionID == "" {
		token, err := answerRandomToken(deps.randomReader())
		if err != nil {
			return err
		}
		options.sessionID = "answer-" + token
	}
	if err := options.validate(); err != nil {
		return err
	}

	publicKey, privateKey, err := answerSigningKey(options.signingKey, deps.randomReader())
	if err != nil {
		return err
	}

	runner := answerRunner{
		options: options,
		transport: answerHTTPTransport{
			baseURL:       options.serverURL,
			operatorToken: options.operatorToken,
			workerToken:   options.workerToken,
			client:        deps.httpClient(),
		},
		resolver:   gitRepoStatusResolver{},
		privateKey: privateKey,
		publicKey:  publicKey,
		random:     deps.randomReader(),
		now:        deps.clock(),
		logs:       logs,
		answered:   make(map[string]struct{}),
	}

	signalCtx, stop := answerSignalContext(ctx) // WO-518@v1
	defer stop()

	return runner.run(signalCtx, out)
}

// WO-95: registers, then polls and heartbeats until cancelled
func (runner *answerRunner) run(ctx context.Context, out io.Writer) error {
	if runner.answered == nil {
		runner.answered = make(map[string]struct{})
	}
	if err := runner.register(ctx); err != nil {
		return err
	}
	encodedPublicKey := answerPublicKeyString(runner.publicKey)
	if err := writeAnswerPublicKeyFile(runner.options.publicKeyFile, encodedPublicKey); err != nil {
		return err
	}
	if err := writeJSON(out, answerStartupOutput{
		Status:          "registered",
		AgentID:         runner.options.agentID,
		SessionID:       runner.options.sessionID,
		ParticipantID:   runner.options.agentID,
		AnswerPublicKey: encodedPublicKey,
	}); err != nil {
		return err
	}
	runner.logf("answerer registered agent_id=%s session_id=%s", runner.options.agentID, runner.options.sessionID)

	if err := runner.pollOnce(ctx); err != nil {
		runner.logf("answerer poll error=%q", err)
	}

	pollTicker := time.NewTicker(runner.options.pollInterval)
	defer pollTicker.Stop()
	heartbeatTicker := time.NewTicker(runner.options.heartbeatInterval)
	defer heartbeatTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-heartbeatTicker.C:
			if err := runner.heartbeat(ctx); err != nil {
				runner.logf("answerer heartbeat error=%q", err)
			}
		case <-pollTicker.C:
			if err := runner.pollOnce(ctx); err != nil {
				runner.logf("answerer poll error=%q", err)
			}
		}
	}
}

// WO-95: registers the answerer's session
func (runner *answerRunner) register(ctx context.Context) error {
	asked := runner.clock()()
	return runner.leaseRenewed(asked, runner.transport.RegisterSession(ctx, runner.sessionPayload()))
}

// WO-481@v2: notes when the last renewal was asked for: the bus counts the lease from the request
func (runner *answerRunner) leaseRenewed(asked time.Time, err error) error {
	if err == nil {
		runner.lastHeartbeat = asked
	}
	return err
}

// WO-481@v1: reading a repository can take answerRepositoryTimeLimit, and no heartbeat goes out during it; one that
// has come due goes out before each message, so that slow repositories in one poll do not let the lease run out
func (runner *answerRunner) heartbeatIfDue(ctx context.Context) {
	if runner.clock()().Sub(runner.lastHeartbeat) < runner.options.heartbeatInterval {
		return
	}
	if err := runner.heartbeat(ctx); err != nil {
		runner.logf("answerer heartbeat error=%q", err)
	}
}

// WO-95: keeps the session online
func (runner *answerRunner) heartbeat(ctx context.Context) error {
	asked := runner.clock()()
	return runner.leaseRenewed(asked, runner.transport.HeartbeatSession(ctx, runner.sessionPayload()))
}

// WO-95: what the answerer announces about itself when it registers
func (runner *answerRunner) sessionPayload() model.AgentSessionPayload {
	leaseExpiresAt := runner.clock()().Add(runner.options.leaseDuration).UTC()
	return model.AgentSessionPayload{
		AgentID:         runner.options.agentID,
		InstallationID:  runner.options.installationID,
		SessionID:       runner.options.sessionID,
		ParticipantID:   runner.options.agentID,
		Capabilities:    []string{"repo_status", "canonical_worktree_status"},
		Roles:           []string{"answerer"},
		AnswerPublicKey: answerPublicKeyString(runner.publicKey), // WO-122: bus distributes declared keys; askers decide trust.
		DeliveryMode:    model.AgentDeliveryQueued,
		SessionStatus:   model.AgentSessionOnline,
		LeaseExpiresAt:  leaseExpiresAt.Format(time.RFC3339),
	}
}

// WO-95: answers each new query once
func (runner *answerRunner) pollOnce(ctx context.Context) error {
	records, err := runner.transport.FetchInbox(ctx, runner.options.sessionID)
	// WO-481@v3: counted from the last renewal, so a slow read does not put it off, with an empty inbox too
	if ctx.Err() == nil {
		runner.heartbeatIfDue(ctx)
	}
	if err != nil {
		return err
	}
	var failures []error // WO-483@v1: one message that fails does not keep the others waiting
	for _, record := range records {
		if ctx.Err() != nil {
			break
		}
		runner.heartbeatIfDue(ctx) // WO-481@v1
		if err := runner.handleMessage(ctx, record); err != nil {
			failures = append(failures, err)
		}
	}

	return errors.Join(failures...)
}

// WO-95: refuses messages that are not verified queries, and answers the rest
func (runner *answerRunner) handleMessage(ctx context.Context, record answerAgentMessageRecord) error {
	recordID := strings.TrimSpace(record.Message.MessageID)
	var query model.Envelope
	if err := json.Unmarshal([]byte(record.Message.Body), &query); err != nil {
		runner.logRefused(recordID, "", "malformed_query_body")
		return runner.deliverIfPossible(ctx, recordID)
	}
	if query.Type != model.MessageTypeQuery {
		runner.logRefused(recordID, query.MessageID, "non_query_message")
		return runner.deliverIfPossible(ctx, recordID)
	}
	if _, exists := runner.answered[query.MessageID]; exists {
		return runner.deliverIfPossible(ctx, recordID)
	}

	queryPayload, queryPublicKey, err := verifiedAnswerQuery(query)
	if err != nil {
		runner.logRefused(recordID, query.MessageID, "query_verification_failed")
		return runner.deliverIfPossible(ctx, recordID)
	}
	if err := model.VerifyEnvelope(query, queryPublicKey); err != nil {
		runner.logRefused(recordID, query.MessageID, "query_signature_verification_failed")
		return runner.deliverIfPossible(ctx, recordID)
	}
	if err := validateAskQueryReadOnly(query); err != nil {
		runner.logRefused(recordID, query.MessageID, "query_not_read_only")
		return runner.deliverIfPossible(ctx, recordID)
	}
	if err := runner.validateQueryRoute(query); err != nil {
		runner.logRefused(recordID, query.MessageID, "query_route_mismatch")
		return runner.deliverIfPossible(ctx, recordID)
	}
	// WO-516@v3: a query queued by an asker whose name is now refused cannot be answered: no send would be taken
	if !usableName(query.From) {
		runner.logRefused(recordID, query.MessageID, "sender_name_outside_rule")
		return runner.deliverIfPossible(ctx, recordID)
	}

	answer, refused, err := runner.buildAnswer(ctx, query, queryPayload)
	if err != nil {
		return err
	}
	request, err := runner.answerSendRequest(answer, queryPayload.QuestionType)
	if err != nil {
		return err
	}

	// WO-95: /deliver only records receipt of the inbound queue item; the signed
	// answer must go through RoleOperator /send because that is the only handler
	// whose request body carries a message payload.
	if err := runner.transport.SendAnswer(ctx, request); err != nil {
		return err
	}
	runner.answered[query.MessageID] = struct{}{}

	if refused {
		runner.logRefused(recordID, query.MessageID, answerUnsupportedQueryClass)
	} else {
		runner.logf(
			"answered query_id=%s question_type=%s answer_id=%s",
			query.MessageID,
			queryPayload.QuestionType,
			answer.MessageID,
		)
	}

	return runner.deliverIfPossible(ctx, recordID)
}

// WO-95: builds the signed answer to a query
func (runner *answerRunner) buildAnswer(
	ctx context.Context,
	query model.Envelope,
	queryPayload askQueryPayload,
) (model.Envelope, bool, error) {
	observedAt := runner.clock()()
	expiresAt := observedAt.Add(runner.options.answerTTL).UTC()
	nonce, err := answerRandomToken(runner.randomReader())
	if err != nil {
		return model.Envelope{}, false, err
	}

	var payload []byte
	refused := false
	switch {
	case isRepoStatusQuestionType(queryPayload.QuestionType):
		asked := runner.clock()()
		facts, err := runner.resolver.ResolveRepoStatus(ctx, repoStatusRequest{
			AgentID:   runner.options.agentID,
			Project:   runner.options.project,
			RepoPath:  runner.options.repoPath,
			LeaseID:   runner.options.leaseID,
			WorkOrder: runner.options.workOrder,
		})
		// WO-481@v2: an asker that waits its default has given up on such a read; whoever runs `answer` hears why
		if took := runner.clock()().Sub(asked); took > defaultAskLiveTimeout {
			runner.logf("answerer reading the repository took %s query_id=%s: the asker needs a longer --timeout",
				took.Round(time.Second), query.MessageID)
		}
		// WO-481@v2: the answer lives from when it is sent, not from before the repository was read
		expiresAt = runner.clock()().Add(runner.options.answerTTL).UTC()
		if err == nil {
			// WO-95@v2: facts too long for an answer are refused once; failing here left the query to every poll
			payload, err = marshalBoundedAnswerPayload(
				repoStatusPayload(repoIdentityQuestionType, facts, observedAt, expiresAt, nonce))
		}
		if err != nil {
			refused = true
			// WO-481@v1: whoever runs `answer` sees why; the asker gets the fixed reason only.
			runner.logf("answerer cannot describe the repository query_id=%s: %v", query.MessageID, err)
			payload, err = marshalBoundedAnswerPayload(unsupportedAnswerPayload{
				UnsupportedQueryClass: answerRepoStatusUnavailable,
				QuestionType:          queryPayload.QuestionType,
				ReadOnly:              true,
				AnsweredBy:            runner.options.agentID,
				ObservedAt:            observedAt,
				ExpiresAt:             expiresAt,
				Nonce:                 nonce,
			})
			if err != nil {
				return model.Envelope{}, false, err
			}
		}
	default:
		refused = true
		asked := boundedQuestionType(queryPayload.QuestionType)
		payload, err = marshalBoundedAnswerPayload(unsupportedAnswerPayload{
			UnsupportedQueryClass: asked,
			QuestionType:          asked,
			ReadOnly:              true,
			AnsweredBy:            runner.options.agentID,
			ObservedAt:            observedAt,
			ExpiresAt:             expiresAt,
			Nonce:                 nonce,
		})
		if err != nil {
			return model.Envelope{}, false, err
		}
	}

	messageToken, err := answerRandomToken(runner.randomReader())
	if err != nil {
		return model.Envelope{}, false, err
	}
	signatureNonce, err := answerRandomToken(runner.randomReader())
	if err != nil {
		return model.Envelope{}, false, err
	}
	messageID := "answer-" + messageToken
	answer := model.Envelope{
		MessageID:      messageID,
		ThreadID:       query.ThreadID,
		From:           runner.options.agentID,
		To:             []string{query.From},
		Type:           model.MessageTypeAnswer,
		Payload:        payload,
		ReplyTo:        query.MessageID,
		Deadline:       &expiresAt,
		SentAt:         observedAt,
		IdempotencyKey: "idem-" + messageID,
		Trace: model.Trace{
			CorrelationID:   query.Trace.CorrelationID,
			Verified:        true,
			PromotionStatus: model.PromotionStatusPassed,
		},
		Security: model.Security{
			Scheme: model.SecuritySchemeEd25519,
			Nonce:  "nonce-" + signatureNonce,
		},
	}
	if query.Scope == model.ScopeTargeted {
		answer.Scope = model.ScopeTargeted
		answer.Recipient = query.From
	}

	signed, err := model.SignEnvelope(answer, runner.privateKey)
	if err != nil {
		return model.Envelope{}, false, err
	}

	return signed, refused, nil
}

// WO-95: addresses the answer back to the asker
func (runner *answerRunner) answerSendRequest(answer model.Envelope, questionType string) (answerSendAgentMessageRequest, error) {
	body, err := json.Marshal(answer)
	if err != nil {
		return answerSendAgentMessageRequest{}, err
	}
	target := answerTargetParticipant(answer)
	if target == "" {
		return answerSendAgentMessageRequest{}, errors.New("answer target participant is required")
	}

	return answerSendAgentMessageRequest{
		MessageID:           answer.MessageID,
		SenderSessionID:     runner.options.sessionID,
		SenderParticipantID: runner.options.agentID,
		TargetParticipantID: target,
		Body:                string(body),
		TTLSeconds:          answerTTLSeconds(runner.options.answerTTL),
	}, nil
}

// WO-95: ignores queries meant for another agent
func (runner *answerRunner) validateQueryRoute(query model.Envelope) error {
	target, err := liveAskQueryTarget(query)
	if err != nil {
		return err
	}
	if target != runner.options.agentID {
		return fmt.Errorf("query target = %q, want %q", target, runner.options.agentID)
	}

	return nil
}

// WO-95: acknowledges a handled message
func (runner *answerRunner) deliverIfPossible(ctx context.Context, messageID string) error {
	if strings.TrimSpace(messageID) == "" {
		return nil
	}

	return runner.transport.DeliverMessage(ctx, messageID, runner.options.sessionID)
}

// WO-95: refusals are visible with their reason
func (runner *answerRunner) logRefused(recordID string, queryID string, reason string) {
	runner.logf("refused message_id=%s query_id=%s reason=%s", recordID, queryID, reason)
}

// WO-95: logging is optional
func (runner *answerRunner) logf(format string, args ...any) {
	if runner.logs == nil {
		return
	}
	// WO-485@v1: one call is one line, and every text value is quoted unless it is plain
	for i, arg := range args {
		if value, ok := arg.(string); ok {
			args[i] = logValue(value)
		}
	}
	_, _ = fmt.Fprintln(runner.logs, safetext.Line(fmt.Sprintf(format, args...)))
}

// WO-95: packs observed facts into the answer
func repoStatusPayload(
	questionType string,
	facts repoStatusFacts,
	observedAt time.Time,
	expiresAt time.Time,
	nonce string,
) repoStatusAnswerPayload {
	payload := repoStatusAnswerPayload{
		QuestionType:      questionType,
		ReadOnly:          true,
		TrustClass:        answerTrustClassToolAsserted,
		AgentID:           facts.AgentID,
		Project:           facts.Project,
		RepoID:            facts.RepoID,
		CanonicalRepoPath: facts.CanonicalRepoPath,
		Remote:            facts.Remote,
		Branch:            facts.Branch,
		GitHeadSHA:        facts.HeadFull,
		AbsoluteGitDir:    facts.AbsoluteGitDir,
		GitDirDev:         facts.GitDirDev,
		GitDirIno:         facts.GitDirIno,
		WorktreeRole:      facts.WorktreeRole,
		LeaseID:           facts.LeaseID,
		WorkOrder:         facts.WorkOrder,
		ObservedAt:        observedAt,
		ExpiresAt:         expiresAt,
		Nonce:             nonce,
	}
	payload.Head.Short = facts.HeadShort
	payload.Head.Full = facts.HeadFull

	return payload
}

// WO-95@v2: the asker chooses the type at any length; what a refusal repeats of it is bounded
func boundedQuestionType(value string) string {
	if len(value) <= store.MaxIDBytes {
		return value
	}
	return strings.ToValidUTF8(value[:store.MaxIDBytes], "")
}

// WO-95: answers have a size limit
func marshalBoundedAnswerPayload(payload any) ([]byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if len(data) > answerMaxPayloadBytes {
		return nil, fmt.Errorf("answer payload is %d bytes, max %d", len(data), answerMaxPayloadBytes)
	}

	return data, nil
}

// WO-95: reads the query payload and the asker's key
func verifiedAnswerQuery(query model.Envelope) (askQueryPayload, ed25519.PublicKey, error) {
	queryPayload, err := decodeAskQueryPayload(query.Payload)
	if err != nil {
		return askQueryPayload{}, nil, err
	}
	publicKey, err := parseAnswerQueryPublicKey(queryPayload.QueryPublicKey)
	if err != nil {
		return askQueryPayload{}, nil, err
	}

	return queryPayload, publicKey, nil
}

// WO-95: rejects a malformed asker key
func parseAnswerQueryPublicKey(encoded string) (ed25519.PublicKey, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil, errors.New("query_public_key is required")
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("query_public_key must be base64 ed25519: %w", err)
	}
	if len(decoded) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("query_public_key size = %d, want %d", len(decoded), ed25519.PublicKeySize)
	}

	return ed25519.PublicKey(decoded), nil
}

// WO-95@v3: the type a status answer is signed with. It states no `dirty`, and an asker of 0.3.6 or earlier refuses it
// rather than read the missing field as "clean".
const repoIdentityQuestionType = "repo_identity"

// WO-95: reports whether a question asks about repository status
func isRepoStatusQuestionType(questionType string) bool {
	switch strings.TrimSpace(questionType) {
	case "repo_status", "canonical_worktree_status":
		return true
	default:
		return false
	}
}

// WO-95: finds who the reply goes to
func answerTargetParticipant(answer model.Envelope) string {
	if answer.Scope == model.ScopeTargeted && answer.Recipient != "" {
		return answer.Recipient
	}
	if len(answer.To) == 1 {
		return answer.To[0]
	}

	return ""
}

// WO-95: answers expire like other messages
func answerTTLSeconds(ttl time.Duration) int {
	if ttl <= 0 {
		return 0
	}
	seconds := int(ttl / time.Second)
	if ttl%time.Second != 0 {
		seconds++
	}
	if seconds < 1 {
		return 1
	}

	return seconds
}

// WO-95: uses the given key or makes one for this run
func answerSigningKey(encoded string, random io.Reader) (ed25519.PublicKey, ed25519.PrivateKey, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		publicKey, privateKey, err := ed25519.GenerateKey(random)
		return publicKey, privateKey, err
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, nil, fmt.Errorf("signing-key must be base64 ed25519 private key or seed: %w", err)
	}
	switch len(decoded) {
	case ed25519.SeedSize:
		privateKey := ed25519.NewKeyFromSeed(decoded)
		return privateKey.Public().(ed25519.PublicKey), privateKey, nil
	case ed25519.PrivateKeySize:
		privateKey := ed25519.PrivateKey(decoded)
		return privateKey.Public().(ed25519.PublicKey), privateKey, nil
	default:
		return nil, nil, fmt.Errorf(
			"signing-key size = %d, want %d byte seed or %d byte private key",
			len(decoded),
			ed25519.SeedSize,
			ed25519.PrivateKeySize,
		)
	}
}

// WO-108: the form in which askers are given the key
func answerPublicKeyString(publicKey ed25519.PublicKey) string {
	return base64.StdEncoding.EncodeToString(publicKey)
}

// WO-108: lets a local asker pick the key up from a file
func writeAnswerPublicKeyFile(path string, encodedPublicKey string) error {
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if dir != "." {
		if err := os.MkdirAll(dir, answerPublicKeyDirMode); err != nil {
			return fmt.Errorf("create public-key-file directory: %w", err)
		}
	}
	if err := os.WriteFile(path, []byte(encodedPublicKey+"\n"), answerPublicKeyFileMode); err != nil {
		return fmt.Errorf("write public-key-file: %w", err)
	}

	return nil
}

// WO-95: ids for answers and sessions
func answerRandomToken(random io.Reader) (string, error) {
	token := make([]byte, answerRandomTokenBytes)
	if _, err := io.ReadFull(random, token); err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(token), nil
}

// WO-95: trims the flag values
func (options *answerOptions) normalize() {
	options.agentID = strings.TrimSpace(options.agentID)
	options.serverURL = strings.TrimRight(strings.TrimSpace(options.serverURL), "/")
	options.sessionID = strings.TrimSpace(options.sessionID)
	options.installationID = strings.TrimSpace(options.installationID)
	options.project = strings.TrimSpace(options.project)
	options.repoPath = strings.TrimSpace(options.repoPath)
	options.operatorToken = strings.TrimSpace(options.operatorToken)
	options.workerToken = strings.TrimSpace(options.workerToken)
	options.signingKey = strings.TrimSpace(options.signingKey)
	options.publicKeyFile = strings.TrimSpace(options.publicKeyFile)
	options.leaseID = strings.TrimSpace(options.leaseID)
	options.workOrder = strings.TrimSpace(options.workOrder)
}

// WO-95: fails fast on missing settings
func (options answerOptions) validate() error {
	switch {
	case options.agentID == "":
		return errors.New("agent is required")
	case options.serverURL == "":
		return errors.New("server is required")
	case options.sessionID == "":
		return errors.New("session-id is required")
	case options.installationID == "":
		return errors.New("installation-id is required")
	case options.project == "":
		return errors.New("project is required")
	case options.repoPath == "":
		return errors.New("repo is required")
	case options.pollInterval <= 0:
		return errors.New("poll-interval must be positive")
	case options.heartbeatInterval <= 0:
		return errors.New("heartbeat-interval must be positive")
	case options.leaseDuration <= 0:
		return errors.New("lease-duration must be positive")
	case options.answerTTL <= 0:
		return errors.New("answer-ttl must be positive")
	case !options.insecure && options.operatorToken == "":
		return errors.New("operator-token is required for answer send (or pass --insecure for a serve --auth-disabled server)")
	case !options.insecure && options.workerToken == "":
		return errors.New("worker-token is required for answer register/inbox/deliver (or pass --insecure for a serve --auth-disabled server)")
	default:
		return nil
	}
}

// WO-95: defaults to a real client
func (deps answerRuntimeDeps) httpClient() askHTTPDoer {
	if deps.client != nil {
		return deps.client
	}

	return plainClient // WO-482@v1
}

// WO-95: defaults to secure randomness
func (deps answerRuntimeDeps) randomReader() io.Reader {
	if deps.random != nil {
		return deps.random
	}

	return cryptoRand.Reader
}

// WO-95: defaults to the current time
func (deps answerRuntimeDeps) clock() func() time.Time {
	if deps.now != nil {
		return deps.now
	}

	return time.Now
}

// WO-95: falls back to the package clock
func (runner answerRunner) clock() func() time.Time {
	if runner.now != nil {
		return runner.now
	}

	return time.Now
}

// WO-95: falls back to the package randomness
func (runner answerRunner) randomReader() io.Reader {
	if runner.random != nil {
		return runner.random
	}

	return cryptoRand.Reader
}

// WO-95: registration uses the worker token
func (transport answerHTTPTransport) RegisterSession(ctx context.Context, payload model.AgentSessionPayload) error {
	return transport.postJSON(ctx, "/v0/agents/sessions/register", transport.workerToken, payload)
}

// WO-95: heartbeats use the worker token
func (transport answerHTTPTransport) HeartbeatSession(ctx context.Context, payload model.AgentSessionPayload) error {
	return transport.postJSON(ctx, "/v0/agents/sessions/heartbeat", transport.workerToken, payload)
}

// WO-95: reads waiting queries
func (transport answerHTTPTransport) FetchInbox(ctx context.Context, sessionID string) ([]answerAgentMessageRecord, error) {
	endpointPath := "/v0/agents/sessions/" + url.PathEscape(sessionID) + "/inbox"
	var responsePayload answerInboxResponse
	if err := transport.doJSON(ctx, http.MethodGet, endpointPath, transport.workerToken, nil, &responsePayload); err != nil {
		return nil, err
	}

	return responsePayload.Messages, nil
}

// WO-95: sending uses the operator token
func (transport answerHTTPTransport) SendAnswer(ctx context.Context, request answerSendAgentMessageRequest) error {
	return transport.postJSON(ctx, "/v0/agents/messages/send", transport.operatorToken, request)
}

// WO-95: marks the query handled
func (transport answerHTTPTransport) DeliverMessage(ctx context.Context, messageID string, sessionID string) error {
	endpointPath := "/v0/agents/messages/" + url.PathEscape(messageID) + "/deliver"
	return transport.postJSON(ctx, endpointPath, transport.workerToken, map[string]string{"session_id": sessionID})
}

// WO-95: shared POST for the calls above
func (transport answerHTTPTransport) postJSON(ctx context.Context, path string, token string, payload any) error {
	return transport.doJSON(ctx, http.MethodPost, path, token, payload, nil)
}

// WO-95: one place that authenticates and checks replies
func (transport answerHTTPTransport) doJSON(
	ctx context.Context,
	method string,
	path string,
	token string,
	payload any,
	responsePayload any,
) error {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}

	endpoint, err := askServerEndpoint(transport.baseURL, path)
	if err != nil {
		return err
	}
	// WO-445@v1: a silent bus holds up neither a poll nor a heartbeat for longer than one call
	ctx, cancel := boundCall(ctx, clientRequestLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if strings.TrimSpace(token) != "" {
		request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}

	response, err := transport.httpClient().Do(request)
	if err != nil {
		return fmt.Errorf("answerer %s %s: %w", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()

	responseBody, err := readReply(response.Body) // WO-445@v1
	if err != nil {
		return err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("answerer %s %s failed: status %d: %s", method, path, response.StatusCode, strings.TrimSpace(string(responseBody)))
	}
	if responsePayload != nil && len(strings.TrimSpace(string(responseBody))) > 0 {
		if err := json.Unmarshal(responseBody, responsePayload); err != nil {
			return fmt.Errorf("answerer %s %s response must be json: %w", method, path, err)
		}
	}
	if err := validateAnswerStatus(responseBody); err != nil {
		return fmt.Errorf("answerer %s %s failed: %w", method, path, err)
	}

	return nil
}

// WO-95: defaults to a real client
func (transport answerHTTPTransport) httpClient() askHTTPDoer {
	if transport.client != nil {
		return transport.client
	}

	return plainClient // WO-482@v1
}

// WO-95: a success code with a rejected status is still a failure
func validateAnswerStatus(responseBody []byte) error {
	if len(strings.TrimSpace(string(responseBody))) == 0 {
		return nil
	}
	var status answerStatusResponse
	if err := json.Unmarshal(responseBody, &status); err != nil {
		return nil
	}
	if status.Status == "" {
		return nil
	}
	switch strings.ToLower(status.Status) {
	case "ok", "accepted", "queued", "registered", "heartbeat", "delivered":
		return nil
	default:
		message := strings.TrimSpace(string(status.Message))
		var textMessage string
		if err := json.Unmarshal(status.Message, &textMessage); err == nil {
			message = strings.TrimSpace(textMessage)
		}
		if message == "" {
			message = status.Status
		}
		return errors.New(message)
	}
}

// WO-95: reads repository facts from git when asked
func (resolver gitRepoStatusResolver) ResolveRepoStatus(ctx context.Context, request repoStatusRequest) (repoStatusFacts, error) {
	// WO-481@v1: one limit over everything read for this answer
	limit := resolver.timeLimit
	if limit <= 0 {
		limit = answerRepositoryTimeLimit
	}
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	facts, err := resolver.readRepoStatus(bounded, request)
	if err == nil && bounded.Err() != nil {
		facts, err = repoStatusFacts{}, bounded.Err() // WO-481@v3: the readings after the work tree are held to it too
	}
	if err != nil && bounded.Err() != nil && ctx.Err() == nil {
		err = fmt.Errorf("the repository was not read within %s: %w", limit, err)
	}
	return facts, err
}

// WO-95: the facts themselves
func (resolver gitRepoStatusResolver) readRepoStatus(ctx context.Context, request repoStatusRequest) (repoStatusFacts, error) {
	repoPath, err := canonicalRepoPath(request.RepoPath)
	if err != nil {
		return repoStatusFacts{}, err
	}
	runGit := resolver.runGit
	if runGit == nil {
		runGit = runAnswerGit // WO-481@v1: the repository is not trusted
	}

	absoluteGitDir, err := runGit(ctx, repoPath, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return repoStatusFacts{}, err
	}
	absoluteGitDir = strings.TrimRight(absoluteGitDir, "\r\n") // WO-95@v8: a folder name may end in a character TrimSpace cuts
	fullHead, shortHead, branch, err := readHead(ctx, repoPath, absoluteGitDir, runGit)
	if err != nil {
		return repoStatusFacts{}, err
	}
	if branch == "" {
		branch = "HEAD"
	}
	remote, err := readOrigin(ctx, repoPath, runGit)
	if err != nil {
		// WO-95@v3: git ends with 1 when the setting is missing; after any other failure the origin is not known
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return repoStatusFacts{}, err
		}
		remote = ""
	}
	gitDirDev, gitDirIno := gitDirDeviceInode(absoluteGitDir)
	worktreeRole, err := gitWorktreeRole(ctx, repoPath, runGit)
	if err != nil {
		return repoStatusFacts{}, err
	}

	return repoStatusFacts{
		AgentID:           request.AgentID,
		Project:           request.Project,
		RepoID:            repoPath,
		CanonicalRepoPath: repoPath,
		Remote:            strings.TrimSpace(remote),
		Branch:            branch, // WO-95@v7: as git stores it; a name may end in a character TrimSpace cuts
		HeadShort:         strings.TrimSpace(shortHead),
		HeadFull:          strings.TrimSpace(fullHead),
		AbsoluteGitDir:    absoluteGitDir,
		GitDirDev:         gitDirDev,
		GitDirIno:         gitDirIno,
		WorktreeRole:      worktreeRole,
		LeaseID:           request.LeaseID,
		WorkOrder:         request.WorkOrder,
	}, nil
}

// WO-478@v2: the origin as it may be shown, read one way by the answerer and by the asker. Without its user part, so
// nothing downstream sees a password kept in the address; a setting of which nothing can be shown is not an absent one.
func readOrigin(
	ctx context.Context,
	repoPath string,
	runGit func(context.Context, string, ...string) (string, error),
) (string, error) {
	raw, err := runGit(ctx, repoPath, "config", "--get", "remote.origin.url")
	if err != nil {
		return "", err
	}
	if raw = strings.TrimRight(raw, "\r\n"); raw == "" {
		return "", nil
	}
	if shown := strings.TrimSpace(withoutUserPart(raw)); shown != "" {
		return shown, nil
	}
	return unreadableRemote, nil
}

// WO-95@v5: far more than a ref name takes
const headFileLimit = 4096

// WO-95@v5: a commit ID as HEAD holds it
var headCommit = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// WO-95@v7: a variable so that a test can replace HEAD between the look and the opening
var openHeadFile = os.Open

// WO-95@v5: what the HEAD file says, in one read: a branch ref or the commit itself. The repository is not trusted, so
// only an ordinary file is read, and only so far. A symbolic link, the reftable stand-in (refs/heads/.invalid) and
// anything else not plainly one of the two is left to git.
func headFile(gitDir string) (ref, commit string, ok bool) {
	path := filepath.Join(gitDir, "HEAD")
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return "", "", false
	}
	file, err := openHeadFile(path)
	if err != nil {
		return "", "", false
	}
	defer func() { _ = file.Close() }()
	// WO-95@v7: the file opened must be the one looked at: a HEAD replaced meanwhile by a symbolic link would be
	// read through it
	if opened, err := file.Stat(); err != nil || !os.SameFile(before, opened) {
		return "", "", false
	}
	data, err := io.ReadAll(io.LimitReader(file, headFileLimit+1))
	if err != nil || len(data) > headFileLimit {
		return "", "", false
	}
	line := strings.TrimRight(string(data), "\r\n")
	if headCommit.MatchString(line) {
		return "", line, true
	}
	name, found := strings.CutPrefix(line, "ref: ")
	if !found || !strings.HasPrefix(name, "refs/") || strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.Contains(name, "/.") || strings.ContainsFunc(name, func(r rune) bool {
		return r <= ' ' || r == 0x7f || strings.ContainsRune(`~^:?*[\`, r)
	}) {
		return "", "", false
	}
	return name, "", true
}

// WO-95@v6: for each worktree `git worktree list` prints the commit together with its branch or "detached", read at one
// time. The main worktree comes first (a submodule's under its git directory); a linked one, which has a "commondir"
// file, is found by its folder. ok is false when the entry of this worktree cannot be told from the output.
func listedHead(
	ctx context.Context,
	repoPath, gitDir string,
	runGit func(context.Context, string, ...string) (string, error),
) (ref, commit string, ok bool, err error) {
	list, err := runGit(ctx, repoPath, "worktree", "list", "--porcelain")
	if err != nil {
		return "", "", false, err
	}
	var folder os.FileInfo
	if _, err := os.Lstat(filepath.Join(gitDir, "commondir")); err == nil {
		top, err := runGit(ctx, repoPath, "rev-parse", "--show-toplevel")
		if err != nil {
			return "", "", false, err
		}
		if folder, err = os.Stat(strings.TrimRight(top, "\r\n")); err != nil {
			return "", "", false, nil
		}
	}
	for _, entry := range strings.Split(list, "\n\n") {
		lines := strings.Split(entry, "\n")
		if folder != nil {
			if listed, err := os.Stat(strings.TrimPrefix(lines[0], "worktree ")); err != nil || !os.SameFile(folder, listed) {
				continue
			}
		}
		if len(lines) < 3 {
			break
		}
		commit, found := strings.CutPrefix(lines[1], "HEAD ")
		ref, onBranch := strings.CutPrefix(lines[2], "branch ")
		if !found || !headCommit.MatchString(commit) || (!onBranch && lines[2] != "detached") {
			break
		}
		if !onBranch {
			ref = ""
		}
		return ref, commit, true, nil
	}
	return "", "", false, nil
}

// WO-95@v4: the branch HEAD names is read once and that name is resolved to its commit, so the two belong
// together whatever happens to HEAD meanwhile. A detached HEAD states no branch; if one has appeared by the time the
// commit is read, it is read once more, then not at all.
func readHead(
	ctx context.Context,
	repoPath, gitDir string,
	runGit func(context.Context, string, ...string) (string, error),
) (full, short, branch string, err error) {
	resolve := func(of, ref string) (string, string, string, error) {
		full, err := runGit(ctx, repoPath, "rev-parse", "--verify", of+"^{commit}")
		if err != nil {
			return "", "", "", err
		}
		short, err := runGit(ctx, repoPath, "rev-parse", "--short", strings.TrimSpace(full))
		return full, short, strings.TrimPrefix(ref, "refs/heads/"), err
	}
	if ref, commit, ok := headFile(gitDir); ok {
		if ref == "" {
			return resolve(commit, "")
		}
		return resolve(ref, ref)
	}
	ref, commit, ok, err := listedHead(ctx, repoPath, gitDir, runGit)
	if err != nil {
		return "", "", "", err
	}
	if ok {
		return resolve(commit, ref)
	}
	namedBranch := func() (string, error) {
		ref, err := runGit(ctx, repoPath, "symbolic-ref", "-q", "HEAD")
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", nil // detached
		}
		return strings.TrimRight(ref, "\r\n"), err
	}
	for range 2 {
		ref, err := namedBranch()
		if err != nil {
			return "", "", "", err
		}
		of := ref
		if of == "" {
			of = "HEAD"
		}
		if full, err = runGit(ctx, repoPath, "rev-parse", "--verify", of+"^{commit}"); err != nil {
			return "", "", "", err
		}
		if ref == "" {
			after, err := namedBranch()
			if err != nil {
				return "", "", "", err
			}
			if after != "" {
				continue
			}
		}
		short, err = runGit(ctx, repoPath, "rev-parse", "--short", strings.TrimSpace(full))
		return full, short, strings.TrimPrefix(ref, "refs/heads/"), err
	}
	return "", "", "", errRepositoryChanged
}

// WO-95@v4: the path made absolute without rewriting it: joining by text would cancel "link/.." before the link is
// followed. Windows reads ".." by the text itself.
func absoluteAsWritten(path string) (string, error) {
	if os.PathSeparator != '/' || filepath.IsAbs(path) {
		if os.PathSeparator != '/' {
			return filepath.Abs(path)
		}
		return path, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if path == "" {
		return dir, nil
	}
	return dir + "/" + path, nil
}

// WO-95@v4: for a folder that may not exist yet. The system resolves what is there; only a missing tail with no ".."
// in it is added to that. "link/.." where the link leads nowhere is refused. A path without ".." is left as it is.
func physicalPath(path string) (string, error) {
	if os.PathSeparator != '/' || !hasParentElement(path) {
		return path, nil
	}
	full, err := absoluteAsWritten(path)
	if err != nil {
		return "", err
	}
	rest := ""
	for {
		resolved, err := filepath.EvalSymlinks(full)
		if err == nil {
			return filepath.Join(resolved, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) { // WO-95@v7: only a missing tail may be joined on
			return "", fmt.Errorf("path %q cannot be resolved: %w", path, err)
		}
		trimmed := strings.TrimRight(full, "/")
		cut := strings.LastIndex(trimmed, "/")
		if cut <= 0 || trimmed[cut+1:] == ".." {
			return "", fmt.Errorf("path %q cannot be resolved: %w", path, err)
		}
		rest, full = filepath.Join(trimmed[cut+1:], rest), full[:cut]
	}
}

// WO-95@v4: whether a path holds a ".." element
func hasParentElement(path string) bool {
	return strings.Contains("/"+filepath.ToSlash(path)+"/", "/../")
}

// WO-95@v4: an existing repository as the system reads its path; a path the system refuses is refused
func canonicalRepoPath(repoPath string) (string, error) {
	full, err := absoluteAsWritten(strings.TrimSpace(repoPath))
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(full)
}

// WO-119: identifies the git directory beyond its path
func gitDirDeviceInode(path string) (uint64, uint64) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0
	}

	return fileInfoDeviceInode(info)
}

// WO-119: reads device and inode where the platform offers them
func fileInfoDeviceInode(info os.FileInfo) (uint64, uint64) {
	if info == nil || info.Sys() == nil {
		return 0, 0
	}

	stat := reflect.ValueOf(info.Sys())
	if stat.Kind() == reflect.Pointer {
		if stat.IsNil() {
			return 0, 0
		}
		stat = stat.Elem()
	}
	if stat.Kind() != reflect.Struct {
		return 0, 0
	}

	// WO-119: avoid a compile-time Unix syscall dependency; non-Unix systems keep path binding.
	return unsignedStatField(stat, "Dev"), unsignedStatField(stat, "Ino")
}

// WO-119: reads platform stat fields without per-platform files
func unsignedStatField(stat reflect.Value, name string) uint64 {
	field := stat.FieldByName(name)
	if !field.IsValid() {
		return 0
	}

	switch field.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		value := field.Int()
		if value < 0 {
			return 0
		}
		return uint64(value)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return field.Uint()
	default:
		return 0
	}
}

// WO-95: says whether this is the main checkout or a linked worktree
func gitWorktreeRole(
	ctx context.Context,
	repoPath string,
	runGit func(context.Context, string, ...string) (string, error),
) (string, error) {
	insideWorktree, err := runGit(ctx, repoPath, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(insideWorktree) != "true" {
		return "bare", nil
	}
	commonDir, err := runGit(ctx, repoPath, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	commonDir = strings.TrimSpace(commonDir)
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repoPath, commonDir)
	}
	// WO-95@v4: git names these folders; one that does not resolve, as below a folder inside a worktree, stays as text
	if canonicalPathForCompare(commonDir) == canonicalPathForCompare(filepath.Join(repoPath, ".git")) {
		return "primary_worktree", nil
	}

	return "linked_worktree", nil
}

// WO-95: runs git inside the named repository
// WO-518@v1: guarded as the calls of `answer` are: the repository is one that was named, not one to trust
func runGitCommand(ctx context.Context, repoPath string, args ...string) (string, error) {
	return runAnswerGit(ctx, repoPath, args...)
}
