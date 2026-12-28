package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	cryptoRand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/safetext"
	"github.com/spf13/cobra"
)

// WO-84: ask defaults, limits and result labels
const (
	defaultAskFrom         = "hivebus/asker"
	defaultAskQuestionType = "direct"
	askMaxQuestionBytes    = 4096 // WO-84: keep query payloads bounded and read-only.
	askRandomTokenBytes    = 16   // WO-84: compact opaque envelope correlation tokens.
	askAnswerDelay         = time.Second
	defaultAskLiveTimeout  = 5 * time.Second
	defaultAskPollInterval = 100 * time.Millisecond
	askSelfRegisterLease   = 24 * time.Hour // WO-108: local dogfood asker sessions should survive daily loops.
	knownAnswerersDirMode  = 0o700          // WO-122: pin metadata is local trust state, not public discovery material.
	knownAnswerersFileMode = 0o600          // WO-122: match known_hosts-style private trust files.
	// WO-518@v1: the most a check reads the addressed repository for
	askRepositoryTimeLimit = 5 * time.Second

	askResponseStatusAnswered   = "answered"   // WO-109: a verified response is present.
	askResponseStatusNoAnswer   = "no_answer"  // WO-109: delivery succeeded but no neuron answered.
	askResponseStatusUnverified = "unverified" // WO-109: delivery succeeded but response provenance failed.
	askResponseStatusSample     = "sample"     // WO-490@v1: an --offline sample: nothing was sent.

	// WO-123: name the observation-context binding level that actually ran, so a
	// weaker verify is never a silent downgrade. Mirror, not oracle.
	askBindingLevelInode  = "git_dir_inode" // asker statted the same .git: dev+ino matched.
	askBindingLevelPath   = "git_dir_path"  // absolute_git_dir path compared, inode unavailable.
	askBindingLevelRepoID = "repo_id_only"  // asker could not resolve the repo locally: string compare only.

	// WO-123: remote-fingerprint check outcome. A mismatch is a hard error, so the
	// only surfaced values are a confirmed match or an unavailable expectation.
	askRemoteCheckMatch       = "match"       // expected remote matched the signed remote.
	askRemoteCheckUnavailable = "unavailable" // no expected remote was set or derivable.
)

// WO-84: clock and randomness can be replaced, so tests are repeatable
var (
	askNow                      = func() time.Time { return time.Now().UTC() }
	askRandomReader             = io.Reader(cryptoRand.Reader)
	askHTTPClient   askHTTPDoer = plainClient
	askSleep                    = time.Sleep

	askDeferredFollowups = []string{"broadcast-query", "offband-query", "answer-caching"}

	// WO-518@v1: git did not answer within the time limit
	errAddressedRepositorySlow = errors.New("the addressed repository could not be read in time")
)

// WO-84: the settings of one ask
type askOptions struct {
	from               string
	to                 string
	questionType       string
	repoPath           string
	expectRemote       string // WO-123: operator-asserted remote URL anchor for cross-machine asks.
	expectRemoteGiven  bool   // WO-123: --expect-remote was set, also to nothing.
	serverURL          string
	offline            bool
	timeout            time.Duration
	pollInterval       time.Duration
	sessionID          string // WO-98: runtime session ID used for live inbox polling.
	operatorToken      string
	workerToken        string // WO-98: RoleWorker bearer token for live ask inbox reads.
	answerPublicKey    string
	answerKeyFile      string // WO-108: local dogfood reads the answerer key without manual copy.
	knownAnswerersFile string // WO-122: tests pin outside the operator's known_answerers file.
	insecure           bool   // WO-104: allow tokenless live ask against a serve --auth-disabled server.
}

// WO-84: askExchange is the local fixture transport for the first ask->answer slice.
// WO-109: live asks also use it to separate delivery success from response success.
type askExchange struct {
	Sample            bool           `json:"sample,omitempty"`             // WO-490@v1: an --offline sample, not an exchange.
	Delivered         bool           `json:"delivered"`                    // WO-109: delivery is hivebus state, separate from response success.
	Recipient         string         `json:"recipient"`                    // WO-109: report the addressed recipient set even when no answer is trusted.
	QueryMessageID    string         `json:"query_message_id"`             // WO-109: correlate delivered-no-answer reports without needing an answer.
	Answers           int            `json:"answers"`                      // WO-109: trusted response count, not delivery success.
	ResponseStatus    string         `json:"response_status"`              // WO-109: distinguish no answer from untrusted response provenance.
	VerificationError string         `json:"verification_error,omitempty"` // WO-109: untrusted responses are provenance failures, not delivery failures.
	BindingLevel      string         `json:"binding_level,omitempty"`      // WO-123: which observation-context level actually verified.
	RemoteCheck       string         `json:"remote_check,omitempty"`       // WO-123: remote-fingerprint check outcome (match | unavailable).
	Query             model.Envelope `json:"query"`
	Answer            model.Envelope `json:"answer"`
	AnswerRedacted    bool           `json:"answer_redacted,omitempty"`  // WO-489@v2: the printed answer is not the signed one: user parts removed, or hidden characters escaped.
	DirtyNotStated    bool           `json:"dirty_not_stated,omitempty"` // WO-95@v3: the signed answer's `dirty` is not printed
	QueryPublicKey    string         `json:"query_public_key"`
	AnswerPublicKey   string         `json:"answer_public_key"`
	DeferredFollowups []string       `json:"deferred_followups"`
	storedReply       string         // WO-108@v2: not printed
}

// observationVerification reports how far the asker's observation-context check got,
// so a weaker verify level is named in output rather than silently accepted (WO-123).
// WO-123: records which checks an answer actually passed
type observationVerification struct {
	BindingLevel string // askBindingLevel*: empty for non-repo_status asks.
	RemoteCheck  string // askRemoteCheck*: empty for non-repo_status asks.
}

// WO-84: query payload has no requested_action or executable field by construction.
type askQueryPayload struct {
	Question       string `json:"question"`
	QuestionType   string `json:"question_type"`
	ReadOnly       bool   `json:"read_only"`
	QueryPublicKey string `json:"query_public_key,omitempty"` // WO-95: answerers need the signed query's verification key in-band.
}

// WO-84: answer payload is bounded metadata from the warm-context fixture receiver.
type askAnswerPayload struct {
	Answer       string `json:"answer"`
	AnsweredBy   string `json:"answered_by"`
	QuestionType string `json:"question_type"`
	ReadOnly     bool   `json:"read_only"`
}

// WO-94: lets tests stand in for the network
type askHTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// WO-94: the server calls a live ask makes
type askLiveTransport struct {
	baseURL       string
	operatorToken string
	workerToken   string // WO-98: separate worker auth for runtime inbox polling.
	client        askHTTPDoer
	now           func() time.Time
	sleep         func(time.Duration)
	trustLog      io.Writer
	registered    map[string]struct{} // WO-108: avoid duplicate self-registration inside one ask run.
	ctx           context.Context     // WO-445@v1: every call ends with the command.
	timeout       time.Duration       // WO-445@v1: the --timeout the calls before the wait are held to.
	deadline      time.Time           // WO-445@v1: the end of the wait, which the polls are held to.
}

// WO-445@v1: the context of one call of a live ask
func (transport askLiveTransport) callContext() (context.Context, context.CancelFunc) {
	remaining := transport.timeout
	if !transport.deadline.IsZero() {
		remaining = transport.deadline.Sub(transport.clock()())
	}
	return boundCall(transport.ctx, remaining)
}

// WO-481@v3: the time an ask may spend reading the addressed repository, over all the replies it looks at
type repositoryBudget struct {
	parent context.Context
	left   time.Duration
}

// WO-481@v3: the budget given, or a whole one for a single reply
func repositoryBudgetOf(given []*repositoryBudget) *repositoryBudget {
	if len(given) > 0 {
		return given[0]
	}
	return &repositoryBudget{left: askRepositoryTimeLimit}
}

// WO-481@v3: a context for what is left; done takes the time used from the budget
func (budget *repositoryBudget) context() (context.Context, func()) {
	parent := budget.parent
	if parent == nil {
		parent = context.Background()
	}
	began := time.Now()
	ctx, cancel := context.WithTimeout(parent, max(budget.left, 0))
	return ctx, func() {
		cancel()
		budget.left -= time.Since(began)
	}
}

// WO-109: awaiting an answer is response provenance; inbox transport errors still
// remain delivery/runtime errors, but no answer and untrusted answers do not.
type askAnswerWaitResult struct {
	Answer            model.Envelope
	Found             bool
	VerificationError string
	BindingLevel      string // WO-123: observation-context level that verified the found answer.
	RemoteCheck       string // WO-123: remote-fingerprint check outcome for the found answer.
	StoredID          string // WO-108@v2: the server's ID of the accepted reply, to acknowledge it
}

// WO-97: signed query envelope travels through the runtime send message contract.
type askSendAgentMessageRequest struct {
	MessageID           string `json:"message_id"`
	SenderSessionID     string `json:"sender_session_id"`
	SenderParticipantID string `json:"sender_participant_id"`
	TargetParticipantID string `json:"target_participant_id"`
	Body                string `json:"body"`
}

// WO-94: the send reply as the server shapes it
type askSendAgentMessageResponse struct {
	Status  string          `json:"status"`
	Message json.RawMessage `json:"message"` // WO-99: runtime returns an object-valued AgentMessage.
	Receipt json.RawMessage `json:"receipt,omitempty"`
}

// WO-84: asks another agent a signed, read-only question
func newAskCommand() *cobra.Command {
	options := askOptions{
		from:         defaultAskFrom,
		questionType: defaultAskQuestionType,
		timeout:      defaultAskLiveTimeout,
		pollInterval: defaultAskPollInterval,
	}

	cmd := &cobra.Command{
		Use:   "ask --to <agent>",
		Short: "Ask a warm agent a read-only signed question",
		Long: strings.Join([]string{
			"Ask a warm agent a read-only signed question.",
			"",
			"Live ask exit semantics:",
			"  delivery failed: non-zero error; the query did not reach the addressed recipient set",
			"  delivered answered: exit 0 with delivered=true and answers=1",
			"  delivered no-answer or unverified answer: exit 0 with delivered=true and answers=0",
			"",
			"--server names the bus to ask over. --offline sends nothing and prints a sample exchange,",
			"marked sample=true and delivered=false.",
		}, "\n"),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			normalizedOptions := options
			normalizedOptions.expectRemoteGiven = cmd.Flags().Changed("expect-remote") // WO-123
			normalizedOptions.normalize()
			// WO-490@v1: with nowhere to send there is no answer to print
			if normalizedOptions.serverURL == "" && !normalizedOptions.offline {
				return errors.New("ask needs --server <url> of a running bus; --offline prints a sample exchange " +
					"that is not sent")
			}
			if err := normalizedOptions.loadAnswerKeyFile(); err != nil {
				return err
			}
			if err := normalizedOptions.validate(); err != nil {
				return err
			}

			question, err := readAskQuestion(cmd.InOrStdin())
			if err != nil {
				return err
			}

			if normalizedOptions.useLiveDelivery() {
				transport := askLiveTransport{
					baseURL:       normalizedOptions.serverURL,
					operatorToken: normalizedOptions.operatorToken,
					workerToken:   normalizedOptions.workerToken,
					client:        askHTTPClient,
					now:           askNow,
					sleep:         askSleep,
					trustLog:      cmd.ErrOrStderr(),
					registered:    make(map[string]struct{}),
					ctx:           cmd.Context(), // WO-445@v1
				}
				exchange, err := buildLiveAskExchange(
					normalizedOptions,
					question,
					askNow(),
					askRandomReader,
					transport,
				)
				if err != nil {
					return err
				}

				if err := writeAskJSON(cmd.OutOrStdout(), exchange); err != nil {
					return err
				}
				// WO-108@v2: an accepted reply is acknowledged once it is printed, so it takes no room in a later read
				if err := transport.acknowledge(exchange.storedReply, normalizedOptions.sessionID); err != nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "ask: the reply was not acknowledged: %v\n", err)
				}
				return nil
			}

			exchange, err := buildAskExchange(normalizedOptions, question, askNow(), askRandomReader)
			if err != nil {
				return err
			}
			return writeAskJSON(cmd.OutOrStdout(), exchange)
		},
	}

	cmd.Flags().StringVar(&options.to, "to", "", "target agent identity")                                     // WO-84: target warm agent.
	cmd.Flags().StringVar(&options.from, "from", defaultAskFrom, "asking agent identity")                     // WO-84: attributable asker.
	cmd.Flags().StringVar(&options.questionType, "type", defaultAskQuestionType, "question type label")       // WO-84: bounded query intent label.
	cmd.Flags().StringVar(&options.repoPath, "repo", "", "addressed repository path for repo_status answers") // WO-119: bind repo_status verification to an addressed worktree.
	cmd.Flags().StringVar(&options.expectRemote, "expect-remote", "", "expected remote URL the answer must report (WO-123: cross-machine anchor)")
	cmd.Flags().StringVar(&options.serverURL, "server", "", "hivebus server URL for live delivery")            // WO-94: opt into server-backed ask.
	cmd.Flags().BoolVar(&options.offline, "offline", false, "send nothing; print a sample exchange")           // WO-94: preserve fixture path.
	cmd.Flags().DurationVar(&options.timeout, "timeout", defaultAskLiveTimeout, "live answer timeout")         // WO-94: bounded live wait.
	cmd.Flags().DurationVar(&options.pollInterval, "poll-interval", defaultAskPollInterval, "answer poll gap") // WO-94: deterministic poll cadence.
	cmd.Flags().StringVar(&options.operatorToken, "operator-token", "", "operator auth token for live ask")    // WO-94: RoleOperator bearer token.
	cmd.Flags().StringVar(&options.sessionID, "session-id", "", "asking agent runtime session ID")             // WO-98: poll a real runtime session.
	cmd.Flags().StringVar(&options.workerToken, "worker-token", "", "worker auth token for live ask inbox")    // WO-98: RoleWorker bearer token.
	cmd.Flags().StringVar(
		&options.answerPublicKey,
		"answer-public-key",
		"",
		"base64 ed25519 public key expected to sign the answer",
	) // WO-94: verify answer provenance before trusting delivery.
	cmd.Flags().StringVar(
		&options.answerKeyFile,
		"answer-public-key-file",
		"",
		"path containing the base64 ed25519 public key expected to sign the answer",
	) // WO-108: local dogfood can consume the answerer's key file without hand-copying.
	cmd.Flags().StringVar(
		&options.knownAnswerersFile,
		"known-answerers-file",
		"",
		"path to the known_answerers pin file",
	) // WO-122: testable override for local answerer trust pins.
	cmd.Flags().BoolVar(&options.insecure, "insecure", false, "allow tokenless live ask against a serve --auth-disabled server") // WO-104: match serve --auth-disabled on the dogfood path.

	return cmd
}

// WO-84: questions read from input have a size limit
func readAskQuestion(reader io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(reader, askMaxQuestionBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > askMaxQuestionBytes {
		return "", fmt.Errorf("question must be at most %d bytes", askMaxQuestionBytes)
	}

	question := strings.TrimSpace(string(data))
	if question == "" {
		return "", errors.New("question is required on stdin")
	}

	return question, nil
}

// WO-84: builds a signed query and, offline, its sample answer
func buildAskExchange(options askOptions, question string, sentAt time.Time, random io.Reader) (askExchange, error) {
	options.normalize()
	if err := options.validate(); err != nil {
		return askExchange{}, err
	}
	if sentAt.IsZero() {
		return askExchange{}, errors.New("sent_at is required")
	}

	queryPublicKey, queryPrivateKey, err := ed25519.GenerateKey(random)
	if err != nil {
		return askExchange{}, err
	}
	answerPublicKey, answerPrivateKey, err := ed25519.GenerateKey(random)
	if err != nil {
		return askExchange{}, err
	}

	query, err := buildSignedAskQuery(options, question, sentAt, queryPrivateKey, random)
	if err != nil {
		return askExchange{}, err
	}

	answer, err := buildFixtureAnswer(query, queryPublicKey, answerPrivateKey, options.to, sentAt.Add(askAnswerDelay), random)
	if err != nil {
		return askExchange{}, err
	}

	// WO-490@v1: the sample shows the shape of an exchange; it was not delivered and nobody answered
	return askExchange{
		Sample:            true,
		Recipient:         options.to,
		QueryMessageID:    query.MessageID,
		ResponseStatus:    askResponseStatusSample,
		Query:             query,
		Answer:            answer,
		QueryPublicKey:    base64.StdEncoding.EncodeToString(queryPublicKey),
		AnswerPublicKey:   base64.StdEncoding.EncodeToString(answerPublicKey),
		DeferredFollowups: append([]string(nil), askDeferredFollowups...),
	}, nil
}

// WO-94: sends a query to a server and reports what verifiably came back
func buildLiveAskExchange(
	options askOptions,
	question string,
	sentAt time.Time,
	random io.Reader,
	transport askLiveTransport,
) (askExchange, error) {
	options.normalize()
	if err := options.validate(); err != nil {
		return askExchange{}, err
	}
	if !options.useLiveDelivery() {
		return askExchange{}, errors.New("server is required for live ask")
	}
	if sentAt.IsZero() {
		return askExchange{}, errors.New("sent_at is required")
	}

	var answerPublicKey ed25519.PublicKey
	var answerPublicKeyEncoded string
	if options.answerPublicKey != "" {
		var err error
		answerPublicKey, err = parseAskPublicKey(options.answerPublicKey)
		if err != nil {
			return askExchange{}, err
		}
		answerPublicKeyEncoded = base64.StdEncoding.EncodeToString(answerPublicKey)
	}

	queryPublicKey, queryPrivateKey, err := ed25519.GenerateKey(random)
	if err != nil {
		return askExchange{}, err
	}

	query, err := buildSignedAskQuery(options, question, sentAt, queryPrivateKey, random)
	if err != nil {
		return askExchange{}, err
	}
	queryPublicKeyEncoded := base64.StdEncoding.EncodeToString(queryPublicKey)

	// WO-445@v1: a silent bus must not hold `ask` past its --timeout
	transport.timeout = options.timeout

	// WO-108: only the explicit insecure dogfood path self-provisions an asker session.
	if err := transport.registerAskerSession(options); err != nil {
		return askExchange{}, err
	}
	sendResponse, err := transport.sendQuery(query, options)
	if err != nil {
		return askExchange{}, err
	}
	if answerPublicKey == nil {
		resolvedKey, err := answerPublicKeyFromSendResponse(sendResponse, options.to)
		if err != nil {
			return askExchange{}, err
		}
		answerPublicKey, err = pinResolvedAnswerKey(
			options.to,
			resolvedKey,
			options.knownAnswerersFile,
			transport.clock()(),
			transport.trustLog,
		)
		if err != nil {
			return askExchange{}, err
		}
		answerPublicKeyEncoded = base64.StdEncoding.EncodeToString(answerPublicKey)
	}

	answerResult, err := transport.awaitAnswer(query, answerPublicKey, options)
	if err != nil {
		return askExchange{}, err
	}

	exchange := askExchange{
		Delivered:         true,
		Recipient:         options.to,
		QueryMessageID:    query.MessageID,
		Answers:           0,
		ResponseStatus:    askResponseStatusNoAnswer,
		Query:             query,
		Answer:            model.Envelope{},
		QueryPublicKey:    queryPublicKeyEncoded,
		AnswerPublicKey:   answerPublicKeyEncoded,
		DeferredFollowups: append([]string(nil), askDeferredFollowups...),
	}
	if answerResult.VerificationError != "" {
		exchange.ResponseStatus = askResponseStatusUnverified
		exchange.VerificationError = answerResult.VerificationError
	}
	if answerResult.Found {
		exchange.Answer = answerResult.Answer
		exchange.storedReply = answerResult.StoredID // WO-108@v2
		exchange.Answers = 1
		exchange.ResponseStatus = askResponseStatusAnswered
		exchange.VerificationError = ""
		exchange.BindingLevel = answerResult.BindingLevel // WO-123: name the level that verified.
		exchange.RemoteCheck = answerResult.RemoteCheck
	}

	return exchange, nil
}

// WO-84: builds a signed, read-only query
func buildSignedAskQuery(
	options askOptions,
	question string,
	sentAt time.Time,
	privateKey ed25519.PrivateKey,
	random io.Reader,
) (model.Envelope, error) {
	payload, err := json.Marshal(askQueryPayload{
		Question:       question,
		QuestionType:   options.questionType,
		ReadOnly:       true,
		QueryPublicKey: base64.StdEncoding.EncodeToString(privateKey.Public().(ed25519.PublicKey)),
	})
	if err != nil {
		return model.Envelope{}, err
	}

	messageToken, err := askRandomToken(random)
	if err != nil {
		return model.Envelope{}, err
	}
	threadToken, err := askRandomToken(random)
	if err != nil {
		return model.Envelope{}, err
	}
	nonceToken, err := askRandomToken(random)
	if err != nil {
		return model.Envelope{}, err
	}

	messageID := "query-" + messageToken
	envelope := model.Envelope{
		MessageID:      messageID,
		ThreadID:       "thread-" + threadToken,
		From:           options.from,
		To:             []string{options.to},
		Type:           model.MessageTypeQuery,
		Payload:        payload,
		SentAt:         sentAt,
		IdempotencyKey: "idem-" + messageID,
		Trace: model.Trace{
			CorrelationID:   "corr-" + threadToken,
			Verified:        true,
			PromotionStatus: model.PromotionStatusPassed,
		},
		Security: model.Security{
			Scheme: model.SecuritySchemeEd25519,
			Nonce:  "nonce-" + nonceToken,
		},
	}

	if err := validateAskQueryReadOnly(envelope); err != nil {
		return model.Envelope{}, err
	}

	return model.SignEnvelope(envelope, privateKey)
}

// WO-84: the offline answer verifies the query before replying
func buildFixtureAnswer(
	query model.Envelope,
	queryPublicKey ed25519.PublicKey,
	answerPrivateKey ed25519.PrivateKey,
	responder string,
	sentAt time.Time,
	random io.Reader,
) (model.Envelope, error) {
	if err := model.VerifyEnvelope(query, queryPublicKey); err != nil {
		return model.Envelope{}, fmt.Errorf("query signature verification failed: %w", err)
	}
	if err := validateAskQueryReadOnly(query); err != nil {
		return model.Envelope{}, err
	}

	queryPayload, err := decodeAskQueryPayload(query.Payload)
	if err != nil {
		return model.Envelope{}, err
	}
	answerPayload, err := json.Marshal(askAnswerPayload{
		Answer:       answerFromWarmContext(queryPayload.Question, responder, queryPayload.QuestionType),
		AnsweredBy:   responder,
		QuestionType: queryPayload.QuestionType,
		ReadOnly:     true,
	})
	if err != nil {
		return model.Envelope{}, err
	}

	messageToken, err := askRandomToken(random)
	if err != nil {
		return model.Envelope{}, err
	}
	nonceToken, err := askRandomToken(random)
	if err != nil {
		return model.Envelope{}, err
	}

	messageID := "answer-" + messageToken
	answer := model.Envelope{
		MessageID:      messageID,
		ThreadID:       query.ThreadID,
		From:           responder,
		To:             []string{query.From},
		Type:           model.MessageTypeAnswer,
		Payload:        answerPayload,
		ReplyTo:        query.MessageID,
		SentAt:         sentAt,
		IdempotencyKey: "idem-" + messageID,
		Trace: model.Trace{
			CorrelationID:   query.Trace.CorrelationID,
			Verified:        true,
			PromotionStatus: model.PromotionStatusPassed,
		},
		Security: model.Security{
			Scheme: model.SecuritySchemeEd25519,
			Nonce:  "nonce-" + nonceToken,
		},
	}

	return model.SignEnvelope(answer, answerPrivateKey)
}

// WO-108: without auth, the asker registers itself first
func (transport askLiveTransport) registerAskerSession(options askOptions) error {
	if !options.insecure {
		return nil
	}
	if transport.registered != nil {
		if _, exists := transport.registered[options.sessionID]; exists {
			return nil
		}
	}

	// WO-519@v3: the same join as say, inbox and listen: a session under another name is not taken over
	ctx, cancel := transport.callContext() // WO-445@v1
	defer cancel()
	join := boardroomOptions{
		serverURL:      transport.baseURL,
		sessionID:      options.sessionID,
		installationID: "local",
		leaseDuration:  askSelfRegisterLease,
		workerToken:    strings.TrimSpace(transport.workerToken),
		client:         transport.httpClient(),
		now:            transport.clock(),
	}
	if _, err := boardroomJoinAndRead(ctx, join, options.from); err != nil {
		return fmt.Errorf("register live ask session: %w", err)
	}
	if transport.registered != nil {
		transport.registered[options.sessionID] = struct{}{}
	}

	return nil
}

// WO-94: sends a signed query to the addressed agent
func (transport askLiveTransport) sendQuery(
	query model.Envelope,
	options askOptions,
) (askSendAgentMessageResponse, error) {
	body, err := json.Marshal(query)
	if err != nil {
		return askSendAgentMessageResponse{}, err
	}

	requestPayload, err := json.Marshal(askSendAgentMessageRequest{
		MessageID:           query.MessageID,
		SenderSessionID:     options.sessionID,
		SenderParticipantID: options.from,
		TargetParticipantID: options.to,
		Body:                string(body),
	})
	if err != nil {
		return askSendAgentMessageResponse{}, err
	}

	endpoint, err := askServerEndpoint(transport.baseURL, "/v0/agents/messages/send")
	if err != nil {
		return askSendAgentMessageResponse{}, err
	}
	ctx, cancel := transport.callContext() // WO-445@v1
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(requestPayload))
	if err != nil {
		return askSendAgentMessageResponse{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(transport.operatorToken) != "" {
		request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(transport.operatorToken))
	}

	response, err := transport.httpClient().Do(request)
	if err != nil {
		return askSendAgentMessageResponse{}, fmt.Errorf("send live ask query: %w", err)
	}
	defer func() { _ = response.Body.Close() }()

	responseBody, err := readReply(response.Body) // WO-445@v1
	if err != nil {
		return askSendAgentMessageResponse{}, err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return askSendAgentMessageResponse{}, fmt.Errorf("send live ask query failed: status %d: %s", response.StatusCode, strings.TrimSpace(string(responseBody)))
	}

	var sendResponse askSendAgentMessageResponse
	if len(strings.TrimSpace(string(responseBody))) > 0 {
		if err := json.Unmarshal(responseBody, &sendResponse); err != nil {
			return askSendAgentMessageResponse{}, fmt.Errorf("send live ask response must be json: %w", err)
		}
	}
	if sendResponse.Status != "" && !strings.EqualFold(sendResponse.Status, "ok") &&
		!strings.EqualFold(sendResponse.Status, "accepted") &&
		!strings.EqualFold(sendResponse.Status, "queued") {
		message := strings.TrimSpace(string(sendResponse.Message))
		var textMessage string
		if err := json.Unmarshal(sendResponse.Message, &textMessage); err == nil {
			message = strings.TrimSpace(textMessage)
		}
		if message == "" {
			message = sendResponse.Status
		}
		return askSendAgentMessageResponse{}, fmt.Errorf("send live ask query failed: %s", message)
	}

	return sendResponse, nil
}

// WO-94: polls until a verifiable answer or the timeout
func (transport askLiveTransport) awaitAnswer(
	query model.Envelope,
	answerPublicKey ed25519.PublicKey,
	options askOptions,
) (askAnswerWaitResult, error) {
	now := transport.clock()
	deadline := now().Add(options.timeout)
	transport.deadline = deadline // WO-445@v1: a poll takes no longer than what is left of the wait
	maxPolls := askMaxLivePolls(options.timeout, options.pollInterval)
	// WO-110: keep scanning for a valid answer after the first bad candidate.
	var verificationError string
	looks := &repositoryBudget{parent: transport.ctx, left: askRepositoryTimeLimit} // WO-481@v3

	after := "" // WO-108@v2: replies to other asks can fill a whole batch and stay until they expire
	for attempt := 0; ; attempt++ {
		batch, err := transport.fetchInboxAnswers(options.sessionID, after)
		if err != nil {
			return askAnswerWaitResult{}, err
		}
		for at, answer := range batch.answers {
			if !isLiveAskAnswerCandidate(query, answer) {
				continue
			}
			verification, err := validateLiveAskAnswerForRepo(query, answer, answerPublicKey, now(), options.repoPath,
				options.expectRemote, looks)
			if err != nil {
				if verificationError == "" {
					verificationError = err.Error()
				}
				continue
			}

			return askAnswerWaitResult{
				Answer:       answer,
				Found:        true,
				BindingLevel: verification.BindingLevel,
				RemoteCheck:  verification.RemoteCheck,
				StoredID:     batch.stored[at],
			}, nil
		}

		// WO-108@v2: the next batch at once, within the wait. An older server gives the same one again.
		if batch.more && batch.last != "" && batch.last != after && now().Before(deadline) {
			after = batch.last
			attempt--
			continue
		}

		if !now().Before(deadline) || attempt+1 >= maxPolls {
			if verificationError != "" {
				return askAnswerWaitResult{VerificationError: verificationError}, nil
			}
			return askAnswerWaitResult{}, nil
		}
		if options.pollInterval <= 0 {
			if verificationError != "" {
				return askAnswerWaitResult{VerificationError: verificationError}, nil
			}
			return askAnswerWaitResult{}, nil
		}
		// WO-538@v1
		if err := pause(transport.ctx, transport.sleeper(), options.pollInterval, deadline.Sub(now())); err != nil {
			return askAnswerWaitResult{}, err
		}
	}
}

func isLiveAskAnswerCandidate(query model.Envelope, answer model.Envelope) bool {
	// WO-109: a partial correlation match is a response provenance error; an
	// unrelated inbox message should not poison this delivered query.
	return answer.ReplyTo == query.MessageID || answer.ThreadID == query.ThreadID
}

// WO-94: the number of polls that fit in the timeout
func askMaxLivePolls(timeout time.Duration, pollInterval time.Duration) int {
	if timeout <= 0 || pollInterval <= 0 {
		return 1
	}

	polls := int(timeout / pollInterval)
	if timeout%pollInterval != 0 {
		polls++
	}

	return polls + 1
}

// WO-94: looks for replies in the asker's inbox
// WO-108@v2: one batch, those stored after the message named
func (transport askLiveTransport) fetchInboxAnswers(sessionID, after string) (askInboxBatch, error) {
	endpoint, err := askServerEndpoint(
		transport.baseURL,
		"/v0/agents/sessions/"+url.PathEscape(sessionID)+"/inbox",
	)
	if err != nil {
		return askInboxBatch{}, err
	}

	if after != "" {
		endpoint += "?" + url.Values{"after": {after}}.Encode()
	}

	ctx, cancel := transport.callContext() // WO-445@v1
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return askInboxBatch{}, err
	}
	if strings.TrimSpace(transport.workerToken) != "" {
		request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(transport.workerToken))
	}

	response, err := transport.httpClient().Do(request)
	if err != nil {
		return askInboxBatch{}, fmt.Errorf("poll live ask inbox: %w", err)
	}
	defer func() { _ = response.Body.Close() }()

	body, err := readReply(response.Body) // WO-445@v1
	if err != nil {
		return askInboxBatch{}, err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return askInboxBatch{}, fmt.Errorf("poll live ask inbox failed: status %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
	}

	return decodeAskInboxBatch(body)
}

// WO-108@v2: acknowledges the accepted reply; a server that names no message has none to acknowledge
func (transport askLiveTransport) acknowledge(messageID, sessionID string) error {
	if messageID == "" {
		return nil
	}
	ctx := transport.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	options := boardroomOptions{serverURL: transport.baseURL, sessionID: sessionID,
		workerToken: strings.TrimSpace(transport.workerToken), client: transport.httpClient()}
	return boardroomDeliver(ctx, options, messageID)
}

// WO-108@v2: the replies of one read, where each came from, and whether more wait behind them
type askInboxBatch struct {
	answers []model.Envelope
	stored  []string // for each reply, the server's ID of the message it came in; empty when not named
	last    string
	more    bool
}

// WO-108@v2: reads the replies as before, and notes the server's message IDs where the reply has them
func decodeAskInboxBatch(body []byte) (askInboxBatch, error) {
	answers, err := decodeAskInboxAnswers(body)
	if err != nil {
		return askInboxBatch{}, err
	}
	batch := askInboxBatch{answers: answers, stored: make([]string, len(answers))}
	var page struct {
		Messages    []json.RawMessage `json:"messages"`
		MoreWaiting bool              `json:"more_waiting"`
	}
	if json.Unmarshal(body, &page) != nil {
		return batch, nil
	}
	batch.more = page.MoreWaiting
	// WO-108@v2: replies are read record by record, so that each keeps the ID of its own record
	var replies []model.Envelope
	var stored []string
	for _, raw := range page.Messages {
		var record struct {
			Message struct {
				MessageID string `json:"message_id"`
			} `json:"message"`
		}
		if json.Unmarshal(raw, &record) != nil {
			record.Message.MessageID = ""
		}
		if record.Message.MessageID != "" {
			batch.last = record.Message.MessageID
		}
		inside, err := decodeAskInboxAnswersDepth(raw, 2, false)
		if err != nil {
			continue
		}
		for _, envelope := range inside {
			replies, stored = append(replies, envelope), append(stored, record.Message.MessageID)
		}
	}
	if len(page.Messages) > 0 {
		batch.answers, batch.stored = replies, stored
	}
	return batch, nil
}

// WO-94: an answer must be signed and match the query
func validateLiveAskAnswer(
	query model.Envelope,
	answer model.Envelope,
	answerPublicKey ed25519.PublicKey,
	now time.Time,
) error {
	_, err := validateLiveAskAnswerForRepo(query, answer, answerPublicKey, now, "", "")

	return err
}

// WO-119: repository answers must describe the repository asked about
func validateLiveAskAnswerForRepo(
	query model.Envelope,
	answer model.Envelope,
	answerPublicKey ed25519.PublicKey,
	now time.Time,
	addressedRepoPath string,
	expectRemote string,
	budget ...*repositoryBudget,
) (observationVerification, error) {
	if answer.Type != model.MessageTypeAnswer {
		return observationVerification{}, fmt.Errorf("answer type = %q, want %q", answer.Type, model.MessageTypeAnswer)
	}
	if answer.ReplyTo != query.MessageID {
		return observationVerification{}, fmt.Errorf("answer reply_to = %q, want %q", answer.ReplyTo, query.MessageID)
	}
	if answer.ThreadID != query.ThreadID {
		return observationVerification{}, fmt.Errorf("answer thread_id = %q, want %q", answer.ThreadID, query.ThreadID)
	}
	if err := validateLiveAskAnswerRoute(query, answer); err != nil {
		return observationVerification{}, err
	}
	if err := model.VerifyEnvelope(answer, answerPublicKey); err != nil {
		return observationVerification{}, fmt.Errorf("answer signature verification failed: %w", err)
	}
	if answer.Deadline != nil && now.After(*answer.Deadline) {
		return observationVerification{}, errors.New("answer is expired")
	}

	return validateLiveAskRepoStatusObservation(query, answer, now, addressedRepoPath, expectRemote, budget...)
}

// WO-119: an answer must be bound to the repository it describes
func validateLiveAskRepoStatusObservation(
	query model.Envelope,
	answer model.Envelope,
	now time.Time,
	addressedRepoPath string,
	expectRemote string,
	budget ...*repositoryBudget,
) (observationVerification, error) {
	queryPayload, err := decodeAskQueryPayload(query.Payload)
	if err != nil {
		return observationVerification{}, err
	}
	if !isRepoStatusQuestionType(queryPayload.QuestionType) {
		return observationVerification{}, nil
	}

	if strings.TrimSpace(addressedRepoPath) == "" {
		return observationVerification{}, errors.New("repo_status addressed repo is required")
	}
	addressedRepoID, err := addressedRepoPathID(addressedRepoPath)
	if err != nil {
		return observationVerification{}, fmt.Errorf("resolve addressed repo: %w", err)
	}

	var payload repoStatusAnswerPayload
	if err := json.Unmarshal(answer.Payload, &payload); err != nil {
		return observationVerification{}, fmt.Errorf("repo_status payload must be json: %w", err)
	}
	// WO-95@v3: a refusal states nothing of the repository; its signature was checked, and it is shown with its reason
	if isRefusalPayload(answer.Payload) {
		return observationVerification{}, nil
	}
	if payload.TrustClass != answerTrustClassToolAsserted {
		return observationVerification{}, fmt.Errorf("repo_status trust_class = %q, want %q", payload.TrustClass, answerTrustClassToolAsserted)
	}
	if !payload.ReadOnly {
		return observationVerification{}, errors.New("repo_status payload must be read_only")
	}
	// WO-95@v3: an answerer of an earlier version signs the type that was asked
	if payload.QuestionType != repoIdentityQuestionType && !isRepoStatusQuestionType(payload.QuestionType) {
		return observationVerification{}, fmt.Errorf("repo_status question_type = %q, want repo_status", payload.QuestionType)
	}
	if strings.TrimSpace(payload.RepoID) == "" {
		return observationVerification{}, errors.New("repo_status repo_id is required")
	}
	if payload.RepoID != addressedRepoID {
		return observationVerification{}, fmt.Errorf("answer observed wrong repo: %s != %s", payload.RepoID, addressedRepoID)
	}
	if strings.TrimSpace(payload.GitHeadSHA) == "" {
		return observationVerification{}, errors.New("repo_status git_head_sha is required")
	}
	if strings.TrimSpace(payload.Head.Full) != "" && payload.GitHeadSHA != payload.Head.Full {
		return observationVerification{}, fmt.Errorf("repo_status git_head_sha = %q, want head.full %q", payload.GitHeadSHA, payload.Head.Full)
	}
	if strings.TrimSpace(payload.AbsoluteGitDir) == "" {
		return observationVerification{}, errors.New("repo_status absolute_git_dir is required")
	}
	if payload.ObservedAt.IsZero() {
		return observationVerification{}, errors.New("repo_status observed_at is required")
	}
	if payload.ExpiresAt.IsZero() {
		return observationVerification{}, errors.New("repo_status expires_at is required")
	}
	if now.After(payload.ExpiresAt) {
		return observationVerification{}, errors.New("repo_status observation is expired")
	}

	// WO-123: remote-fingerprint anchor. Hard-reject a mismatch whenever an expectation
	// is explicit or locally derivable; only an absent expectation is named unavailable.
	// WO-518@v1: reading the addressed repository is held to a time limit
	// WO-481@v3: one budget for every reply of an ask, under the command's context
	ctx, done := repositoryBudgetOf(budget).context()
	defer done()
	remoteCheck, err := verifyRepoStatusRemoteWithin(ctx, addressedRepoID, expectRemote, payload.Remote)
	if err != nil {
		return observationVerification{}, err
	}

	expectedGitDir, expectedDev, expectedIno, resolved := addressedRepoGitIdentity(ctx, addressedRepoID)
	if ctx.Err() != nil {
		return observationVerification{}, errAddressedRepositorySlow
	}
	if !resolved {
		return observationVerification{BindingLevel: askBindingLevelRepoID, RemoteCheck: remoteCheck}, nil
	}
	if canonicalPathForCompare(payload.AbsoluteGitDir) != canonicalPathForCompare(expectedGitDir) {
		return observationVerification{}, fmt.Errorf("answer observed wrong git dir: %s != %s", payload.AbsoluteGitDir, expectedGitDir)
	}
	if payload.GitDirDev == 0 || payload.GitDirIno == 0 || expectedDev == 0 || expectedIno == 0 {
		return observationVerification{BindingLevel: askBindingLevelPath, RemoteCheck: remoteCheck}, nil
	}
	if payload.GitDirDev != expectedDev || payload.GitDirIno != expectedIno {
		return observationVerification{}, fmt.Errorf(
			"answer observed wrong git dir inode: %d:%d != %d:%d",
			payload.GitDirDev,
			payload.GitDirIno,
			expectedDev,
			expectedIno,
		)
	}

	return observationVerification{BindingLevel: askBindingLevelInode, RemoteCheck: remoteCheck}, nil
}

// verifyRepoStatusRemote anchors the signed remote against an operator-asserted or
// locally-derived expectation (WO-123). A mismatch is a distinct observation-context
// error; an absent expectation is reported as unavailable, never silently matched.
// WO-123: compares the signed remote with the expected one, after normalizing
func verifyRepoStatusRemote(addressedRepoID, expectRemote, signedRemote string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), askRepositoryTimeLimit)
	defer cancel()
	return verifyRepoStatusRemoteWithin(ctx, addressedRepoID, expectRemote, signedRemote)
}

// WO-95@v4: a refusal is a reply that holds the fields of a refusal and nothing else
func isRefusalPayload(data []byte) bool {
	var fields map[string]json.RawMessage
	var refusal unsupportedAnswerPayload
	if json.Unmarshal(data, &fields) != nil || json.Unmarshal(data, &refusal) != nil || refusal.UnsupportedQueryClass == "" {
		return false
	}
	for name := range fields {
		switch name {
		case "unsupported_query_class", "question_type", "read_only", "answered_by", "observed_at", "expires_at", "nonce":
		default:
			return false
		}
	}
	return true
}

// WO-481@v2: the same check within a limit the caller already runs
func verifyRepoStatusRemoteWithin(ctx context.Context, addressedRepoID, expectRemote, signedRemote string) (string, error) {
	expected := strings.TrimSpace(expectRemote)
	explicit := expected != ""
	if !explicit {
		origin, err := addressedRepoOrigin(ctx, addressedRepoID)
		if ctx.Err() != nil {
			return "", errAddressedRepositorySlow
		}
		if err == nil {
			expected = strings.TrimSpace(origin)
		}
	}
	if expected == "" {
		return askRemoteCheckUnavailable, nil
	}
	// WO-478@v2: both sides are compared, and quoted, without their user parts; an address with nothing left
	// matches nothing.
	signed, expected := withoutUserPart(signedRemote), withoutUserPart(expected)
	// WO-520@v1: an address that could not be read is no repository
	named := normalizeRemoteURL(signed) // WO-123: of which something must be left to compare
	if named != "" && signed != unreadableRemote && expected != unreadableRemote && normalizeRemoteURL(expected) == named {
		return askRemoteCheckMatch, nil
	}
	if signed == unreadableRemote || expected == unreadableRemote {
		return "", fmt.Errorf("answer observed wrong remote: a remote address cannot be read, so it cannot be compared "+
			"(signed %q, expected %q)", signed, expected)
	}
	if explicit {
		return "", fmt.Errorf("answer observed wrong remote: signed remote %q does not match --expect-remote %q", signed, expected)
	}

	return "", fmt.Errorf("answer observed wrong remote: signed remote %q does not match addressed repo origin %q", signed, expected)
}

// addressedRepoOrigin derives the addressed repo's origin URL from a local clone, so a
// same-machine asker gets a remote anchor without an explicit flag (WO-123). A repo with
// no origin (or no local clone) returns an error, surfaced upstream as unavailable.
// WO-123: reads the local origin URL to compare against
// WO-489@v1: the setting as written, which is what `answer` reports. `git remote get-url` applies the asker's rewrite
// rules, which refused honest answers and could put a password of the asker's into the error (also hivebus/WO-259).
func addressedRepoOrigin(ctx context.Context, repoPath string) (string, error) {
	origin, err := readOrigin(ctx, repoPath, runGitCommand)
	if err != nil {
		return "", err
	}
	if origin == "" {
		return "", errors.New("addressed repo has no origin remote")
	}

	return origin, nil
}

// normalizeRemoteURL reduces common git remote URL spellings of the same repo to a shared
// host/path form for comparison (WO-123). It is deliberately structural only: it equates
// scheme and suffix variants but never folds case or merges genuinely distinct hosts/orgs.
// WO-123: different spellings of one remote compare equal
func normalizeRemoteURL(raw string) string {
	value := withoutUserPart(raw) // WO-520@v1: one reading of where a user part ends
	if value == "" {
		return ""
	}
	// scp-like form: git@host:org/repo -> host/org/repo
	if !strings.Contains(value, "://") {
		value = strings.Replace(value, ":", "/", 1)
	} else {
		value = value[strings.Index(value, "://")+len("://"):]
	}
	value = strings.TrimRight(value, "/")
	value = strings.TrimSuffix(value, ".git")

	return strings.TrimRight(value, "/")
}

// WO-119: local identity of the repository, when it can be read
func addressedRepoGitIdentity(ctx context.Context, repoPath string) (string, uint64, uint64, bool) {
	absoluteGitDir, err := runGitCommand(ctx, repoPath, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", 0, 0, false
	}
	absoluteGitDir = strings.TrimSpace(absoluteGitDir)
	if absoluteGitDir == "" {
		return "", 0, 0, false
	}
	dev, ino := gitDirDeviceInode(absoluteGitDir)

	return absoluteGitDir, dev, ino, true
}

// WO-95@v4: the addressed repository may be on another computer, so a path that does not resolve here is used as
// written, unless it holds "..": dropping that by the text could name another checkout.
func addressedRepoPathID(path string) (string, error) {
	canonical, err := canonicalRepoPath(path)
	if err == nil || hasParentElement(path) {
		return canonical, err
	}
	return filepath.Abs(strings.TrimSpace(path))
}

// WO-119: resolves a path for comparison, else returns the trimmed text
func canonicalPathForCompare(path string) string {
	canonical, err := canonicalRepoPath(path)
	if err != nil {
		return strings.TrimSpace(path)
	}

	return canonical
}

// WO-102: an answer must come from the asked agent, back to the asker
func validateLiveAskAnswerRoute(query model.Envelope, answer model.Envelope) error {
	target, err := liveAskQueryTarget(query)
	if err != nil {
		return err
	}
	// WO-101: bind signed answers to this targeted ask route.
	if answer.From != target {
		return fmt.Errorf("answer from = %q, want %q", answer.From, target)
	}
	// WO-102: canonical targeted routing may replace the legacy answer.to mirror.
	if answer.Scope == model.ScopeTargeted {
		if answer.Recipient == "" {
			return errors.New("answer recipient is required for targeted route")
		}
		if answer.Recipient != query.From {
			return fmt.Errorf("answer recipient = %q, want %q", answer.Recipient, query.From)
		}
		if len(answer.To) > 1 {
			return fmt.Errorf("answer to count = %d, want 0 or 1 mirror recipient %q", len(answer.To), answer.Recipient)
		}
		if len(answer.To) == 1 && answer.To[0] != answer.Recipient {
			return fmt.Errorf("answer to = %q, want recipient %q", answer.To[0], answer.Recipient)
		}

		return nil
	}
	if answer.Scope != "" {
		return fmt.Errorf("answer scope = %q, want %q", answer.Scope, model.ScopeTargeted)
	}
	// WO-101: preserve the legacy single-To route contract.
	if len(answer.To) != 1 {
		return fmt.Errorf("answer to count = %d, want 1 recipient %q", len(answer.To), query.From)
	}
	if answer.To[0] != query.From {
		return fmt.Errorf("answer to = %q, want %q", answer.To[0], query.From)
	}
	if answer.Recipient != "" && answer.Recipient != query.From {
		return fmt.Errorf("answer recipient = %q, want %q", answer.Recipient, query.From)
	}

	return nil
}

func liveAskQueryTarget(query model.Envelope) (string, error) {
	// WO-102: prefer canonical targeted query recipient when present.
	if query.Scope == model.ScopeTargeted {
		if query.Recipient == "" {
			return "", errors.New("query recipient is required for targeted route")
		}
		if len(query.To) > 1 {
			return "", fmt.Errorf("query to count = %d, want 0 or 1 mirror recipient %q", len(query.To), query.Recipient)
		}
		if len(query.To) == 1 && query.To[0] != query.Recipient {
			return "", fmt.Errorf("query to = %q, want recipient %q", query.To[0], query.Recipient)
		}

		return query.Recipient, nil
	}
	if query.Scope != "" {
		return "", fmt.Errorf("query scope = %q, want %q", query.Scope, model.ScopeTargeted)
	}
	// WO-101: legacy live ask is still a single targeted recipient.
	if len(query.To) != 1 {
		return "", fmt.Errorf("query target count = %d, want 1", len(query.To))
	}
	if query.Recipient != "" && query.Recipient != query.To[0] {
		return "", fmt.Errorf("query recipient = %q, want %q", query.Recipient, query.To[0])
	}

	return query.To[0], nil
}

// WO-84: a query must be read-only and carry no action or executable field
func validateAskQueryReadOnly(envelope model.Envelope) error {
	if envelope.Type != model.MessageTypeQuery {
		return fmt.Errorf("ask query must use type %q", model.MessageTypeQuery)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(envelope.Payload, &raw); err != nil {
		return fmt.Errorf("query payload must be json: %w", err)
	}
	if _, exists := raw["requested_action"]; exists {
		return errors.New("query payload must not include requested_action")
	}
	if _, exists := raw["executable"]; exists {
		return errors.New("query payload must not include executable")
	}

	query, err := decodeAskQueryPayload(envelope.Payload)
	if err != nil {
		return err
	}
	if !query.ReadOnly {
		return errors.New("query payload must be read_only")
	}

	return nil
}

// WO-94: pulls answers out of the inbox reply
func decodeAskInboxAnswers(data []byte) ([]model.Envelope, error) {
	return decodeAskInboxAnswersDepth(data, 0, true)
}

// WO-100: keep the top-level inbox contract strict but tolerate stale nested bodies.
func decodeAskInboxAnswersDepth(data []byte, depth int, strict bool) ([]model.Envelope, error) {
	if depth > 4 {
		if !strict {
			return nil, nil
		}
		return nil, errors.New("live ask inbox nesting is too deep")
	}

	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, nil
	}

	var envelope model.Envelope
	if err := json.Unmarshal(data, &envelope); err == nil && envelope.Type != "" {
		return []model.Envelope{envelope}, nil
	}

	var envelopeList []model.Envelope
	if err := json.Unmarshal(data, &envelopeList); err == nil {
		envelopes := make([]model.Envelope, 0, len(envelopeList))
		for _, listEnvelope := range envelopeList {
			if listEnvelope.Type != "" {
				envelopes = append(envelopes, listEnvelope)
			}
		}
		if len(envelopes) > 0 {
			return envelopes, nil
		}
	}

	var rawList []json.RawMessage
	if err := json.Unmarshal(data, &rawList); err == nil {
		var answers []model.Envelope
		for _, raw := range rawList {
			nested, err := decodeAskInboxAnswersDepth(raw, depth+1, false)
			if err != nil {
				// WO-100: stale queue entries may not be ask envelopes; keep scanning.
				continue
			}
			answers = append(answers, nested...)
		}

		return answers, nil
	}

	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		if !strict {
			return nil, nil
		}
		return nil, fmt.Errorf("live ask inbox must be json: %w", err)
	}

	var answers []model.Envelope
	for _, key := range []string{"messages", "items", "inbox", "answers"} {
		raw, exists := object[key]
		if !exists {
			continue
		}
		nested, err := decodeAskInboxAnswersDepth(raw, depth+1, false)
		if err != nil {
			if strict {
				return nil, err
			}
			continue
		}
		answers = append(answers, nested...)
	}

	for _, key := range []string{"body", "Body"} {
		raw, exists := object[key]
		if !exists {
			continue
		}
		var body string
		if err := json.Unmarshal(raw, &body); err != nil {
			if strict {
				return nil, fmt.Errorf("live ask inbox body must be a string: %w", err)
			}
			continue
		}
		nested, err := decodeAskInboxAnswersDepth([]byte(body), depth+1, false)
		if err != nil {
			if strict {
				return nil, err
			}
			continue
		}
		answers = append(answers, nested...)
	}

	for _, key := range []string{"envelope", "message"} {
		raw, exists := object[key]
		if !exists {
			continue
		}
		nested, err := decodeAskInboxAnswersDepth(raw, depth+1, false)
		if err != nil {
			if strict {
				return nil, err
			}
			continue
		}
		answers = append(answers, nested...)
	}

	return answers, nil
}

// WO-84: reads the question fields from an envelope
func decodeAskQueryPayload(payload json.RawMessage) (askQueryPayload, error) {
	var query askQueryPayload
	if err := json.Unmarshal(payload, &query); err != nil {
		return askQueryPayload{}, fmt.Errorf("query payload must be json: %w", err)
	}
	if strings.TrimSpace(query.Question) == "" {
		return askQueryPayload{}, errors.New("query.question is required")
	}
	if strings.TrimSpace(query.QuestionType) == "" {
		return askQueryPayload{}, errors.New("query.question_type is required")
	}

	return query, nil
}

// WO-94: rejects a malformed answer key
func parseAskPublicKey(encoded string) (ed25519.PublicKey, error) {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, fmt.Errorf("answer public key must be base64 ed25519: %w", err)
	}
	if len(decoded) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("answer public key size = %d, want %d", len(decoded), ed25519.PublicKeySize)
	}

	return ed25519.PublicKey(decoded), nil
}

// WO-122: learns the target's key from the send reply
func answerPublicKeyFromSendResponse(response askSendAgentMessageResponse, agentID string) (string, error) {
	var message struct {
		TargetAnswerPublicKey string `json:"target_answer_public_key"`
	}
	if len(response.Message) > 0 {
		if err := json.Unmarshal(response.Message, &message); err != nil {
			return "", fmt.Errorf("decode live ask send response message: %w", err)
		}
	}
	resolvedKey := strings.TrimSpace(message.TargetAnswerPublicKey)
	if resolvedKey == "" {
		return "", fmt.Errorf("answer public key for agent %s is not available from bus session record", agentID)
	}

	return resolvedKey, nil
}

// WO-122: a key learned once may not silently change
func pinResolvedAnswerKey(
	agentID string,
	encodedKey string,
	knownAnswerersFile string,
	now time.Time,
	log io.Writer,
) (ed25519.PublicKey, error) {
	publicKey, err := parseAskPublicKey(encodedKey)
	if err != nil {
		return nil, err
	}
	path, err := knownAnswerersPath(knownAnswerersFile)
	if err != nil {
		return nil, err
	}

	pinnedKey, found, err := loadKnownAnswererPin(path, agentID)
	if err != nil {
		return nil, err
	}
	if found {
		pinnedPublicKey, err := parseAskPublicKey(pinnedKey)
		if err != nil {
			return nil, fmt.Errorf("known answerer pin for agent %s is invalid: %w", agentID, err)
		}
		if bytes.Equal(pinnedPublicKey, publicKey) {
			return publicKey, nil
		}
		return nil, fmt.Errorf(
			"answer key mismatch for agent %s: pinned %s, bus offers %s -- possible impersonation; if the answerer legitimately rotated keys, remove the entry from %s",
			agentID,
			answerKeyFingerprint(pinnedPublicKey),
			answerKeyFingerprint(publicKey),
			path,
		)
	}

	if now.IsZero() {
		now = time.Now().UTC()
	}
	canonicalKey := base64.StdEncoding.EncodeToString(publicKey)
	if err := appendKnownAnswererPin(path, agentID, canonicalKey, now.UTC()); err != nil {
		return nil, err
	}
	if log != nil {
		_, _ = fmt.Fprintf(log, "pinned agent_id=%s fingerprint=%s\n", agentID, answerKeyFingerprint(publicKey))
	}

	return publicKey, nil
}

// WO-122: where pinned keys are kept
func knownAnswerersPath(path string) (string, error) {
	if strings.TrimSpace(path) != "" {
		return strings.TrimSpace(path), nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve known_answerers path: %w", err)
	}

	return filepath.Join(homeDir, ".hivebus", "known_answerers"), nil
}

// WO-122: looks up the key pinned for an agent
func loadKnownAnswererPin(path string, agentID string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read known_answerers: %w", err)
	}

	lines := strings.Split(string(data), "\n")
	for lineNumber, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return "", false, fmt.Errorf("known_answerers line %d must be: agent_id base64-key first-seen-rfc3339", lineNumber+1)
		}
		if _, err := time.Parse(time.RFC3339, fields[2]); err != nil {
			return "", false, fmt.Errorf("known_answerers line %d first-seen must be RFC3339: %w", lineNumber+1, err)
		}
		if fields[0] == agentID {
			return fields[1], true, nil
		}
	}

	return "", false, nil
}

// WO-122: records the first key seen for an agent
func appendKnownAnswererPin(path string, agentID string, encodedKey string, firstSeen time.Time) error {
	if err := os.MkdirAll(filepath.Dir(path), knownAnswerersDirMode); err != nil {
		return fmt.Errorf("create known_answerers directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, knownAnswerersFileMode)
	if err != nil {
		return fmt.Errorf("open known_answerers: %w", err)
	}
	defer func() {
		_ = file.Close()
	}()
	if err := file.Chmod(knownAnswerersFileMode); err != nil {
		return fmt.Errorf("chmod known_answerers: %w", err)
	}
	if _, err := fmt.Fprintf(file, "%s %s %s\n", agentID, encodedKey, firstSeen.Format(time.RFC3339)); err != nil {
		return fmt.Errorf("write known_answerers: %w", err)
	}

	return nil
}

// WO-122: a digest that names a key in messages
func answerKeyFingerprint(publicKey ed25519.PublicKey) string {
	sum := sha256.Sum256(publicKey)
	return hex.EncodeToString(sum[:])
}

// WO-108: reads the answer key from a file
func (options *askOptions) loadAnswerKeyFile() error {
	if options.answerKeyFile == "" {
		return nil
	}

	data, err := os.ReadFile(options.answerKeyFile)
	if err != nil {
		return fmt.Errorf("read answer-public-key-file: %w", err)
	}
	fileKey := strings.TrimSpace(string(data))
	if fileKey == "" {
		return errors.New("answer-public-key-file is empty")
	}
	if options.answerPublicKey != "" && options.answerPublicKey != fileKey {
		return errors.New("answer-public-key and answer-public-key-file differ")
	}
	options.answerPublicKey = fileKey

	return nil
}

// WO-94: builds request URLs and rejects malformed server addresses
func askServerEndpoint(rawBaseURL string, endpointPath string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil {
		return "", fmt.Errorf("server URL is invalid: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("server URL must use http or https")
	}
	if parsed.Host == "" {
		return "", errors.New("server URL must include a host")
	}

	// WO-153@v2: endpointPath comes escaped, so a "/" in an ID stays inside its segment and is escaped once
	decoded, err := url.PathUnescape(endpointPath)
	if err != nil {
		return "", fmt.Errorf("server URL is invalid: %w", err)
	}
	escaped := strings.TrimRight(parsed.EscapedPath(), "/") + endpointPath
	parsed.Path, parsed.RawPath = strings.TrimRight(parsed.Path, "/")+decoded, escaped
	parsed.RawQuery = ""
	parsed.Fragment = ""

	return parsed.String(), nil
}

// WO-84: the sample answer text used offline
// WO-490@v1: it says it is a sample, so that it cannot be read as the addressed agent's answer
func answerFromWarmContext(question string, responder string, questionType string) string {
	if strings.Contains(strings.ToLower(question), "which workledger checkout is canonical") {
		return fmt.Sprintf(
			"sample canonical checkout answer, not from %s (%s): nothing was sent",
			responder,
			questionType,
		)
	}

	return fmt.Sprintf("sample answer, not from %s (%s): nothing was sent. The question was: %s",
		responder, questionType, question)
}

// WO-84: random tokens for ids and nonces
func askRandomToken(random io.Reader) (string, error) {
	token := make([]byte, askRandomTokenBytes)
	if _, err := io.ReadFull(random, token); err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(token), nil
}

// WO-84: output is machine readable
func writeAskJSON(writer io.Writer, exchange askExchange) error {
	// WO-489@v1: every exchange is printed here, so this is where an address loses its user part
	payload, changed, err := shownPayload(exchange.Answer.Payload)
	if err != nil {
		return fmt.Errorf("print answer: %w", err)
	}
	// WO-95@v3: an earlier answerer states `dirty`, which could say clean of a changed work tree
	payload, exchange.DirtyNotStated, err = withoutDirtyStatement(payload)
	if err != nil {
		return fmt.Errorf("print answer: %w", err)
	}
	exchange.Answer.Payload = payload
	// WO-489@v2: printing escapes hidden characters, which changes the bytes of the signed answer too
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("print answer: %w", err)
	}
	exchange.AnswerRedacted = changed || exchange.DirtyNotStated || !bytes.Equal(safetext.JSON(encoded), encoded)

	return writeJSON(writer, exchange) // WO-485@v1
}

// WO-489@v1: an answerer of an earlier version reports the remote as configured, user part included. The copy that is
// printed has it removed; every other value stays as it was, and a payload with nothing to remove stays untouched.
func shownPayload(payload json.RawMessage) (json.RawMessage, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return payload, false, nil
	}
	shown := bytes.NewBufferString("{")
	changed := false
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, false, err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false, err
		}
		name, _ := key.(string)
		var remote string
		if strings.EqualFold(name, "remote") && json.Unmarshal(value, &remote) == nil {
			if cleaned := withoutUserPart(remote); cleaned != strings.TrimSpace(remote) {
				if value, err = json.Marshal(cleaned); err != nil {
					return nil, false, err
				}
				changed = true
			}
		}
		encodedName, err := json.Marshal(name)
		if err != nil {
			return nil, false, err
		}
		if shown.Len() > 1 {
			shown.WriteByte(',')
		}
		shown.Write(encodedName)
		shown.WriteByte(':')
		shown.Write(value)
	}
	if !changed {
		return payload, false, nil
	}
	shown.WriteByte('}')
	return shown.Bytes(), true, nil
}

// WO-95@v3: replaces the value of `dirty` in the printed copy; every other value stays as it was
func withoutDirtyStatement(payload json.RawMessage) (json.RawMessage, bool, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil {
		return payload, false, nil
	}
	changed := false
	for name := range fields {
		if strings.EqualFold(name, "dirty") {
			fields[name], changed = json.RawMessage(`"not stated"`), true
		}
	}
	if !changed {
		return payload, false, nil
	}
	shown, err := json.Marshal(fields)
	return shown, true, err
}

// WO-84: trims the flag values
func (options *askOptions) normalize() {
	options.from = strings.TrimSpace(options.from)
	options.to = strings.TrimSpace(options.to)
	options.questionType = strings.TrimSpace(options.questionType)
	options.repoPath = strings.TrimSpace(options.repoPath)
	options.serverURL = strings.TrimRight(strings.TrimSpace(options.serverURL), "/")
	options.sessionID = strings.TrimSpace(options.sessionID)
	options.operatorToken = strings.TrimSpace(options.operatorToken)
	options.workerToken = strings.TrimSpace(options.workerToken)
	options.answerPublicKey = strings.TrimSpace(options.answerPublicKey)
	options.answerKeyFile = strings.TrimSpace(options.answerKeyFile)
	options.knownAnswerersFile = strings.TrimSpace(options.knownAnswerersFile)
}

// WO-84: fails fast on missing or conflicting flags
func (options askOptions) validate() error {
	switch {
	case options.from == "":
		return errors.New("from is required")
	case options.to == "":
		return errors.New("to is required")
	case !model.ValidName(options.to): // WO-516@v1: the name is written into a line of the pin file
		return nameRefusal("to")
	case options.useLiveDelivery() && !model.ValidName(options.from): // WO-516@v4: refused here, not by the server
		return nameRefusal("from")
	case options.useLiveDelivery() && options.sessionID != "" && !model.ValidName(options.sessionID):
		return nameRefusal("session-id")
	// WO-123: an expected remote that cannot be read is no anchor; refused here, before anything is sent
	case (options.expectRemoteGiven || options.expectRemote != "") && // WO-123: the flag was set, whatever its value
		(normalizeRemoteURL(options.expectRemote) == "" || withoutUserPart(options.expectRemote) == unreadableRemote):
		return errors.New("--expect-remote is not a repository address that can be compared")
	case options.questionType == "":
		return errors.New("type is required")
	case isRepoStatusQuestionType(options.questionType) && options.repoPath == "":
		return errors.New("repo is required for repo_status ask verification")
	case options.offline && options.serverURL != "":
		return errors.New("offline cannot be combined with server")
	case options.timeout < 0:
		return errors.New("timeout must be non-negative")
	case options.pollInterval < 0:
		return errors.New("poll-interval must be non-negative")
	case options.useLiveDelivery() && options.sessionID == "":
		return errors.New("session-id is required for live ask inbox polling")
	case options.useLiveDelivery() && !options.insecure && options.operatorToken == "":
		return errors.New("operator-token is required for live ask send (or pass --insecure for a serve --auth-disabled server)")
	case options.useLiveDelivery() && !options.insecure && options.workerToken == "":
		return errors.New("worker-token is required for live ask inbox polling (or pass --insecure for a serve --auth-disabled server)")
	default:
		return nil
	}
}

// WO-94: a server means live delivery unless offline is asked
func (options askOptions) useLiveDelivery() bool {
	return options.serverURL != "" && !options.offline
}

// WO-94: defaults to a real client
func (transport askLiveTransport) httpClient() askHTTPDoer {
	if transport.client != nil {
		return transport.client
	}

	return plainClient // WO-482@v1
}

// WO-94: defaults to the package clock
func (transport askLiveTransport) clock() func() time.Time {
	if transport.now != nil {
		return transport.now
	}

	return time.Now
}

// WO-94: waiting between polls is replaceable
func (transport askLiveTransport) sleeper() func(time.Duration) {
	if transport.sleep != nil {
		return transport.sleep
	}

	return time.Sleep
}
