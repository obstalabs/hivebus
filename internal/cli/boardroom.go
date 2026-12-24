package cli

import (
	"bytes"
	"context"
	cryptoRand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/spf13/cobra"
)

// WO-153: size, lifetime and polling limits for the message commands
const (
	boardroomMaxMessageBytes = 8192 // WO-153: keep generic boardroom messages bounded.
	boardroomRandomBytes     = 16
	defaultBoardroomTTL      = time.Hour
	defaultBoardroomLease    = 24 * time.Hour
	defaultListenTimeout     = 30 * time.Second
	defaultListenPoll        = 500 * time.Millisecond
	// WO-440: the messages were read, and one of them could not be marked delivered
	boardroomDeliverFailed = "deliver_failed"
)

// WO-153: client, randomness and clock, replaceable in tests
var (
	boardroomHTTPClient askHTTPDoer = http.DefaultClient
	boardroomRandom     io.Reader   = cryptoRand.Reader
	boardroomNow                    = func() time.Time { return time.Now().UTC() }
	boardroomSleep                  = time.Sleep
)

// WO-153: flags shared by say, inbox and listen
type boardroomOptions struct {
	serverURL      string
	sessionID      string
	installationID string
	participantID  string
	from           string
	to             string
	operatorToken  string
	workerToken    string
	insecure       bool
	messageID      string
	ttl            time.Duration
	leaseDuration  time.Duration
	ack            bool
	timeout        time.Duration
	pollInterval   time.Duration
}

// WO-153: the send request body
type boardroomSendRequest struct {
	MessageID           string `json:"message_id"`
	SenderSessionID     string `json:"sender_session_id"`
	SenderParticipantID string `json:"sender_participant_id"`
	TargetParticipantID string `json:"target_participant_id"`
	Body                string `json:"body"`
	TTLSeconds          int    `json:"ttl_seconds,omitempty"`
}

// WO-153: what say prints
type boardroomSendOutput struct {
	Status              string `json:"status"`
	MessageID           string `json:"message_id"`
	SenderSessionID     string `json:"sender_session_id"`
	SenderParticipantID string `json:"sender_participant_id"`
	TargetParticipantID string `json:"target_participant_id"`
	TargetAgentID       string `json:"target_agent_id,omitempty"`
}

// WO-153: the server's reply to a send
type boardroomSendResponse struct {
	Status  string                `json:"status"`
	Message boardroomAgentMessage `json:"message"`
}

// WO-153: the server's inbox reply
type boardroomInboxResponse struct {
	Status   string                   `json:"status"`
	Session  boardroomAgentSession    `json:"session"`
	Messages []boardroomMessageRecord `json:"messages"`
}

// WO-153: what inbox prints
type boardroomInboxOutput struct {
	Status    string                   `json:"status"`
	Session   boardroomAgentSession    `json:"session"`
	Messages  []boardroomMessageRecord `json:"messages"`
	Delivered []string                 `json:"delivered,omitempty"`
	Error     string                   `json:"error,omitempty"`
}

// WO-153: what listen prints for a message, timeout or bus failure
type boardroomListenOutput struct {
	Status    string                   `json:"status"`
	Session   boardroomAgentSession    `json:"session,omitempty"`
	Messages  []boardroomMessageRecord `json:"messages,omitempty"`
	Delivered []string                 `json:"delivered,omitempty"` // WO-172: mirror inbox --ack receipt reporting.
	Error     string                   `json:"error,omitempty"`
}

// WO-153: the session fields the commands read
type boardroomAgentSession struct {
	AgentID        string `json:"agent_id"`
	InstallationID string `json:"installation_id"`
	SessionID      string `json:"session_id"`
	ParticipantID  string `json:"participant_id"`
	DeliveryMode   string `json:"delivery_mode"`
	SessionStatus  string `json:"session_status"`
	LeaseExpiresAt string `json:"lease_expires_at"`
	RegisteredAt   string `json:"registered_at"`
	LastSeenAt     string `json:"last_seen_at"`
}

// WO-153: one inbox entry
type boardroomMessageRecord struct {
	Message boardroomAgentMessage `json:"message"`
}

// WO-153: the message fields the commands read
type boardroomAgentMessage struct {
	MessageID             string `json:"message_id"`
	SenderSessionID       string `json:"sender_session_id"`
	SenderParticipantID   string `json:"sender_participant_id"`
	TargetParticipantID   string `json:"target_participant_id"`
	TargetAgentID         string `json:"target_agent_id,omitempty"`
	TargetAnswerPublicKey string `json:"target_answer_public_key,omitempty"`
	ChannelID             string `json:"channel_id,omitempty"`
	Body                  string `json:"body"`
	CreatedAt             string `json:"created_at"`
	ExpiresAt             string `json:"expires_at"`
	State                 string `json:"state"`
}

// WO-153: the say command sends one bounded text message
func newSayCommand() *cobra.Command {
	options := boardroomOptions{
		installationID: "local",
		ttl:            defaultBoardroomTTL,
		leaseDuration:  defaultBoardroomLease,
	}

	cmd := &cobra.Command{
		Use:          "say --server <url> --from <participant> --to <participant> [message]",
		Short:        "Send a bounded text message through Hivebus",
		Args:         cobra.ArbitraryArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			options.normalize()
			body, err := readBoardroomMessage(args, cmd.InOrStdin())
			if err != nil {
				return err
			}
			return runBoardroomSay(cmd.Context(), cmd.OutOrStdout(), options, body)
		},
	}

	cmd.Flags().StringVar(&options.serverURL, "server", "", "hivebus server URL")
	cmd.Flags().StringVar(&options.from, "from", "", "sender participant identity")
	cmd.Flags().StringVar(&options.to, "to", "", "target participant identity")
	cmd.Flags().StringVar(&options.sessionID, "session-id", "", "sender runtime session ID")
	cmd.Flags().StringVar(&options.installationID, "installation-id", "local", "installation identity")
	cmd.Flags().StringVar(&options.messageID, "message-id", "", "explicit message ID")
	cmd.Flags().DurationVar(&options.ttl, "ttl", defaultBoardroomTTL, "message time to live")
	cmd.Flags().DurationVar(&options.leaseDuration, "lease-duration", defaultBoardroomLease, "sender session lease duration")
	cmd.Flags().StringVar(&options.operatorToken, "operator-token", "", "operator auth token for send")
	cmd.Flags().StringVar(&options.workerToken, "worker-token", "", "worker auth token for session registration")
	cmd.Flags().BoolVar(&options.insecure, "insecure", false, "allow tokenless calls against a serve --auth-disabled server")
	addSecretFileFlags(cmd, map[string]*string{"operator-token": &options.operatorToken, "worker-token": &options.workerToken})
	return cmd
}

// WO-153: the inbox command reads queued messages
func newInboxCommand() *cobra.Command {
	options := boardroomOptions{
		installationID: "local",
		leaseDuration:  defaultBoardroomLease,
	}

	cmd := &cobra.Command{
		Use:          "inbox --server <url> --session-id <id>",
		Short:        "Read a Hivebus participant inbox",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			options.normalize()
			return runBoardroomInbox(cmd.Context(), cmd.OutOrStdout(), options)
		},
	}

	addBoardroomInboxFlags(cmd, &options)
	return cmd
}

// WO-153: the listen command polls until a message or timeout
func newListenCommand() *cobra.Command {
	options := boardroomOptions{
		installationID: "local",
		leaseDuration:  defaultBoardroomLease,
		timeout:        defaultListenTimeout,
		pollInterval:   defaultListenPoll,
	}

	cmd := &cobra.Command{
		Use:          "listen --server <url> --session-id <id>",
		Short:        "Poll a Hivebus participant inbox until a message or timeout",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			options.normalize()
			return runBoardroomListen(cmd.Context(), cmd.OutOrStdout(), options)
		},
	}

	addBoardroomInboxFlags(cmd, &options)
	cmd.Flags().DurationVar(&options.timeout, "timeout", defaultListenTimeout, "maximum time to wait")
	cmd.Flags().DurationVar(&options.pollInterval, "poll-interval", defaultListenPoll, "poll interval")
	return cmd
}

// WO-153: flags shared by inbox and listen
func addBoardroomInboxFlags(cmd *cobra.Command, options *boardroomOptions) {
	cmd.Flags().StringVar(&options.serverURL, "server", "", "hivebus server URL")
	cmd.Flags().StringVar(&options.sessionID, "session-id", "", "runtime session ID")
	cmd.Flags().StringVar(&options.participantID, "participant", "", "participant identity to register before reading")
	cmd.Flags().StringVar(&options.installationID, "installation-id", "local", "installation identity")
	cmd.Flags().DurationVar(&options.leaseDuration, "lease-duration", defaultBoardroomLease, "session lease duration")
	cmd.Flags().StringVar(&options.workerToken, "worker-token", "", "worker auth token for inbox and delivery")
	cmd.Flags().BoolVar(&options.insecure, "insecure", false, "allow tokenless calls against a serve --auth-disabled server")
	cmd.Flags().BoolVar(&options.ack, "ack", false, "mark returned messages delivered")
	addSecretFileFlags(cmd, map[string]*string{"worker-token": &options.workerToken})
}

// WO-153: registers the sender, then sends
func runBoardroomSay(ctx context.Context, out io.Writer, options boardroomOptions, body string) error {
	if err := options.validateSay(); err != nil {
		return err
	}
	if err := boardroomEnsureSession(ctx, options, options.from); err != nil {
		return err
	}
	messageID := options.messageID
	if messageID == "" {
		token, err := boardroomRandomToken(boardroomRandom)
		if err != nil {
			return err
		}
		messageID = "hbm-" + token
	}

	request := boardroomSendRequest{
		MessageID:           messageID,
		SenderSessionID:     options.sessionID,
		SenderParticipantID: options.from,
		TargetParticipantID: options.to,
		Body:                body,
	}
	if options.ttl > 0 {
		request.TTLSeconds = boardroomTTLSeconds(options.ttl)
	}

	var response boardroomSendResponse
	if err := boardroomRequest(ctx, options, http.MethodPost, "/v0/agents/messages/send", options.operatorToken, request, &response); err != nil {
		return err
	}
	return writeJSON(out, boardroomSendOutput{
		Status:              firstNonEmpty(response.Status, "queued"),
		MessageID:           firstNonEmpty(response.Message.MessageID, messageID),
		SenderSessionID:     firstNonEmpty(response.Message.SenderSessionID, options.sessionID),
		SenderParticipantID: firstNonEmpty(response.Message.SenderParticipantID, options.from),
		TargetParticipantID: firstNonEmpty(response.Message.TargetParticipantID, options.to),
		TargetAgentID:       response.Message.TargetAgentID,
	})
}

// WO-153: prints the inbox and any acknowledged ids
func runBoardroomInbox(ctx context.Context, out io.Writer, options boardroomOptions) error {
	if err := options.validateInbox(); err != nil {
		return err
	}
	response, delivered, err := boardroomFetchAndMaybeAck(ctx, options)
	output := boardroomInboxOutput{
		Status:    "ok",
		Session:   response.Session,
		Messages:  response.Messages,
		Delivered: delivered,
	}
	if err != nil {
		// WO-440: what was read is printed even though marking it delivered failed.
		if len(response.Messages) == 0 {
			return err
		}
		output.Status, output.Error = boardroomDeliverFailed, err.Error()
		return errors.Join(err, writeJSON(out, output))
	}
	return writeJSON(out, output)
}

// WO-153: message, timeout and bus failure are reported distinctly
func runBoardroomListen(ctx context.Context, out io.Writer, options boardroomOptions) error {
	if err := options.validateListen(); err != nil {
		return err
	}
	deadline := boardroomNow().Add(options.timeout)
	for {
		response, delivered, err := boardroomFetchAndMaybeAck(ctx, options)
		if err != nil {
			failure := boardroomListenOutput{Status: "bus_down", Error: err.Error()}
			if len(response.Messages) > 0 {
				failure.Status, failure.Session = boardroomDeliverFailed, response.Session
				failure.Messages, failure.Delivered = response.Messages, delivered
			}
			_ = writeJSON(out, failure)
			return err
		}
		if len(response.Messages) > 0 {
			return writeJSON(out, boardroomListenOutput{
				Status:    "message",
				Session:   response.Session,
				Messages:  response.Messages,
				Delivered: delivered,
			})
		}
		if !boardroomNow().Before(deadline) || options.timeout <= 0 || options.pollInterval <= 0 {
			return writeJSON(out, boardroomListenOutput{Status: "timeout", Session: response.Session})
		}
		boardroomSleep(options.pollInterval)
	}
}

// WO-153: reads the inbox and acknowledges only when asked
func boardroomFetchAndMaybeAck(ctx context.Context, options boardroomOptions) (boardroomInboxResponse, []string, error) {
	if strings.TrimSpace(options.participantID) != "" {
		if err := boardroomEnsureSession(ctx, options, options.participantID); err != nil {
			return boardroomInboxResponse{}, nil, err
		}
	}
	path := "/v0/agents/sessions/" + url.PathEscape(options.sessionID) + "/inbox"
	var response boardroomInboxResponse
	if err := boardroomRequest(ctx, options, http.MethodGet, path, options.workerToken, nil, &response); err != nil {
		return boardroomInboxResponse{}, nil, err
	}
	if response.Status == "" {
		response.Status = "ok"
	}
	if !options.ack || len(response.Messages) == 0 {
		return response, nil, nil
	}
	delivered := make([]string, 0, len(response.Messages))
	for _, record := range response.Messages {
		messageID := strings.TrimSpace(record.Message.MessageID)
		if messageID == "" {
			continue
		}
		if err := boardroomDeliver(ctx, options, messageID); err != nil {
			return response, delivered, err
		}
		delivered = append(delivered, messageID)
	}
	return response, delivered, nil
}

// boardroomEnsureSession registers the session only if the server has none by that ID, or an expired one.
// WO-440: registering over a session replaces what it holds, the answer key of a running answerer too.
func boardroomEnsureSession(ctx context.Context, options boardroomOptions, participantID string) error {
	var live boardroomInboxResponse
	path := "/v0/agents/sessions/" + url.PathEscape(options.sessionID) + "/inbox"
	err := boardroomRequest(ctx, options, http.MethodGet, path, options.workerToken, nil, &live)
	var refused *boardroomStatusError
	switch {
	case errors.As(err, &refused) && refused.code == http.StatusNotFound:
		return boardroomRegister(ctx, options, participantID)
	case err != nil:
		return err
	case live.Session.ParticipantID != strings.TrimSpace(participantID):
		return fmt.Errorf("session %q belongs to %q, not %q; pass another --session-id",
			options.sessionID, live.Session.ParticipantID, participantID)
	default:
		return nil
	}
}

// WO-153: registers the participant's session
func boardroomRegister(ctx context.Context, options boardroomOptions, participantID string) error {
	participantID = strings.TrimSpace(participantID)
	if participantID == "" {
		return errors.New("participant identity is required for registration")
	}
	payload := model.AgentSessionPayload{
		AgentID:        participantID,
		InstallationID: options.installationID,
		SessionID:      options.sessionID,
		ParticipantID:  participantID,
		Capabilities:   []string{"boardroom_message"},
		Roles:          []string{"participant"},
		DeliveryMode:   model.AgentDeliveryQueued,
		SessionStatus:  model.AgentSessionOnline,
		LeaseExpiresAt: boardroomNow().Add(options.leaseDuration).UTC().Format(time.RFC3339),
	}
	return boardroomRequest(ctx, options, http.MethodPost, "/v0/agents/sessions/register", options.workerToken, payload, nil)
}

// WO-153: marks one message delivered
func boardroomDeliver(ctx context.Context, options boardroomOptions, messageID string) error {
	payload := struct {
		SessionID string `json:"session_id"`
	}{SessionID: options.sessionID}
	path := "/v0/agents/messages/" + url.PathEscape(messageID) + "/deliver"
	return boardroomRequest(ctx, options, http.MethodPost, path, options.workerToken, payload, nil)
}

// WO-440: a refusal that keeps its status, so that a missing session can be told from a failed call
type boardroomStatusError struct {
	code int
	text string
}

// WO-440: a refusal reads as before while keeping its status code.
func (e *boardroomStatusError) Error() string { return e.text }

// WO-153: one JSON request with an optional bearer token
func boardroomRequest(
	ctx context.Context,
	options boardroomOptions,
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
	endpoint, err := askServerEndpoint(options.serverURL, path)
	if err != nil {
		return err
	}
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
	response, err := boardroomHTTPClient.Do(request)
	if err != nil {
		return fmt.Errorf("boardroom %s %s: %w", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()

	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return &boardroomStatusError{code: response.StatusCode, text: fmt.Sprintf(
			"boardroom %s %s failed: status %d: %s", method, path, response.StatusCode, strings.TrimSpace(string(responseBody)))}
	}
	if responsePayload != nil && strings.TrimSpace(string(responseBody)) != "" {
		if err := json.Unmarshal(responseBody, responsePayload); err != nil {
			return fmt.Errorf("boardroom %s %s response must be json: %w", method, path, err)
		}
	}
	return nil
}

// WO-153: takes the message from arguments or stdin, within the limit
func readBoardroomMessage(args []string, reader io.Reader) (string, error) {
	if len(args) > 0 {
		message := strings.TrimSpace(strings.Join(args, " "))
		if message == "" {
			return "", errors.New("message is required")
		}
		if len(message) > boardroomMaxMessageBytes {
			return "", fmt.Errorf("message must be at most %d bytes", boardroomMaxMessageBytes)
		}
		return message, nil
	}
	data, err := io.ReadAll(io.LimitReader(reader, boardroomMaxMessageBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > boardroomMaxMessageBytes {
		return "", fmt.Errorf("message must be at most %d bytes", boardroomMaxMessageBytes)
	}
	message := strings.TrimSpace(string(data))
	if message == "" {
		return "", errors.New("message is required on stdin or argv")
	}
	return message, nil
}

// WO-153: trims flag values and defaults the installation
func (options *boardroomOptions) normalize() {
	options.serverURL = strings.TrimRight(strings.TrimSpace(options.serverURL), "/")
	options.sessionID = strings.TrimSpace(options.sessionID)
	options.installationID = strings.TrimSpace(options.installationID)
	options.participantID = strings.TrimSpace(options.participantID)
	options.from = strings.TrimSpace(options.from)
	options.to = strings.TrimSpace(options.to)
	options.operatorToken = strings.TrimSpace(options.operatorToken)
	options.workerToken = strings.TrimSpace(options.workerToken)
	options.messageID = strings.TrimSpace(options.messageID)
	if options.installationID == "" {
		options.installationID = "local"
	}
}

// WO-153: say needs sender, target and tokens unless insecure
func (options boardroomOptions) validateSay() error {
	if err := options.validateCommon(); err != nil {
		return err
	}
	switch {
	case options.from == "":
		return errors.New("from is required")
	case options.to == "":
		return errors.New("to is required")
	case options.ttl < 0:
		return errors.New("ttl must be non-negative")
	case !options.insecure && options.operatorToken == "":
		return errors.New("operator-token is required for say (or pass --insecure for a serve --auth-disabled server)")
	case !options.insecure && options.workerToken == "":
		return errors.New("worker-token is required for sender registration (or pass --insecure for a serve --auth-disabled server)")
	default:
		return nil
	}
}

// WO-153: inbox needs only the common flags
func (options boardroomOptions) validateInbox() error {
	return options.validateCommon()
}

// WO-153: listen also needs non-negative timing
func (options boardroomOptions) validateListen() error {
	if err := options.validateCommon(); err != nil {
		return err
	}
	switch {
	case options.timeout < 0:
		return errors.New("timeout must be non-negative")
	case options.pollInterval < 0:
		return errors.New("poll-interval must be non-negative")
	default:
		return nil
	}
}

// WO-153: server, session, lease and worker token checks
func (options boardroomOptions) validateCommon() error {
	switch {
	case options.serverURL == "":
		return errors.New("server is required")
	case options.sessionID == "":
		return errors.New("session-id is required")
	case options.leaseDuration <= 0:
		return errors.New("lease-duration must be positive")
	case !options.insecure && options.workerToken == "":
		return errors.New("worker-token is required (or pass --insecure for a serve --auth-disabled server)")
	default:
		return nil
	}
}

// WO-153: a random token for message ids
func boardroomRandomToken(random io.Reader) (string, error) {
	token := make([]byte, boardroomRandomBytes)
	if _, err := io.ReadFull(random, token); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(token), nil
}

// WO-164: a positive lifetime rounds up, never to zero
func boardroomTTLSeconds(ttl time.Duration) int {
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

// WO-153: prefers the server's value over the local one
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
