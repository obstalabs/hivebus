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
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/obstalabs/hivebus/internal/loopback"
	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/outbound"
	"github.com/obstalabs/hivebus/internal/store"
	"github.com/spf13/cobra"
)

// WO-492@v1: one read prints at most boardroomMaxReadBytes, which an agent's shell tool shows whole; a message that
// is larger alone is printed by itself. boardroomErrorRoom of it is kept for an error after the read, and an error's
// text is cut to boardroomMaxErrorText bytes (six times that once escaped, at most).
const (
	boardroomMaxReadBytes = 24 << 10
	boardroomErrorRoom    = 2 << 10
	boardroomMaxErrorText = 300
)

// WO-153: size, lifetime and polling limits for the message commands
const (
	boardroomMaxMessageBytes = 8192 // WO-153: keep generic boardroom messages bounded.
	boardroomRandomBytes     = 16
	defaultBoardroomTTL      = time.Hour
	defaultBoardroomLease    = 24 * time.Hour
	defaultListenTimeout     = 30 * time.Second
	defaultListenPoll        = 500 * time.Millisecond
	boardroomDialLimit       = 30 * time.Second // WO-153: the default transport's own dial limit.
)

// WO-153: say, inbox and listen reach a bus on this machine only, whatever tokens they are given.
var errBoardroomOtherMachine = errors.New("say, inbox and listen reach a bus on this machine only " +
	"(localhost, 127.0.0.1 or ::1); for a bus elsewhere, forward its port over SSH and give the local end")

// WO-153: client, randomness and clock, replaceable in tests
var (
	boardroomHTTPClient askHTTPDoer = newBoardroomClient(http.ProxyFromEnvironment)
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
	expectedName   string // WO-519@v1: --expect-participant, checked without joining
	// WO-519@v1: --expect-participant was set, also to nothing
	expectedNameGiven bool
	participantGiven  bool // WO-519@v1: the same for --participant
	from              string
	to                string
	operatorToken     string
	workerToken       string
	insecure          bool
	messageID         string
	ttl               time.Duration
	leaseDuration     time.Duration
	ack               bool
	timeout           time.Duration
	pollInterval      time.Duration
	deadline          time.Time        // WO-445@v1: the end of listen's wait, which its calls are held to.
	client            askHTTPDoer      // WO-519@v3: ask joins through its own client
	now               func() time.Time // WO-519@v3: ask's clock sets its lease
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
	Status      string                   `json:"status"`
	Session     boardroomAgentSession    `json:"session"`
	Messages    []boardroomMessageRecord `json:"messages"`
	MoreWaiting bool                     `json:"more_waiting"` // WO-492@v1
	LeftOut     int                      `json:"-"`            // WO-516@v1: counted here, never taken from a server
	// WO-530@v1: the server now says what it left out itself; that count is added to LeftOut once the check for an
	// older server is done
	ServerLeftOut int `json:"left_out"`
}

// WO-153: what inbox prints
type boardroomInboxOutput struct {
	Status      string                   `json:"status"`
	Session     boardroomAgentSession    `json:"session"`
	Messages    []boardroomMessageRecord `json:"messages"`
	Delivered   []string                 `json:"delivered,omitempty"`
	MoreWaiting bool                     `json:"more_waiting,omitempty"` // WO-492@v1
	LeftOut     int                      `json:"left_out,omitempty"`     // WO-516@v1: names outside the rule
	Error       string                   `json:"error,omitempty"`        // WO-440: an acknowledgement that failed.
}

// WO-153: what listen prints for a message, timeout or bus failure
type boardroomListenOutput struct {
	Status      string                   `json:"status"`
	Session     boardroomAgentSession    `json:"session,omitempty"`
	Messages    []boardroomMessageRecord `json:"messages,omitempty"`
	Delivered   []string                 `json:"delivered,omitempty"`    // WO-172: mirror inbox --ack receipt reporting.
	MoreWaiting bool                     `json:"more_waiting,omitempty"` // WO-492@v1
	LeftOut     int                      `json:"left_out,omitempty"`     // WO-516@v1: names outside the rule
	Error       string                   `json:"error,omitempty"`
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
	// WO-519@v2: read to tell an answerer's session, never printed
	AnswerPublicKey string `json:"answer_public_key,omitempty"`
	keyed           bool
}

// WO-153: one inbox entry
type boardroomMessageRecord struct {
	Message boardroomAgentMessage `json:"message"`
}

// WO-153: the message fields the commands read
type boardroomAgentMessage struct {
	MessageID             string        `json:"message_id"`
	SenderSessionID       string        `json:"sender_session_id,omitempty"` // WO-519@v1: read, never printed
	SenderParticipantID   string        `json:"sender_participant_id"`
	SenderVerified        neverVerified `json:"sender_verified"`       // WO-491@v1: printed with every message
	SenderNote            string        `json:"sender_note,omitempty"` // WO-516@v3: set here, never taken from a server
	TargetParticipantID   string        `json:"target_participant_id"`
	TargetAgentID         string        `json:"target_agent_id,omitempty"`
	TargetAnswerPublicKey string        `json:"target_answer_public_key,omitempty"`
	ChannelID             string        `json:"channel_id,omitempty"`
	Body                  string        `json:"body"`
	BodyCut               bool          `json:"body_cut,omitempty"`   // WO-521@v1: set here, never taken from a server
	BodyBytes             int           `json:"body_bytes,omitempty"` // WO-521@v1: the size of the whole body
	CreatedAt             string        `json:"created_at"`
	ExpiresAt             string        `json:"expires_at"`
	State                 string        `json:"state"`
}

// WO-491@v1: hivebus proves nothing about who sent a message: the sender names itself. This prints false whatever a
// reply holds.
type neverVerified struct{}

// WO-491@v1: every printed message says its sender was not verified
func (neverVerified) MarshalJSON() ([]byte, error) { return []byte("false"), nil }

// WO-491@v1: nothing a server sends can claim a sender was verified
func (*neverVerified) UnmarshalJSON([]byte) error { return nil }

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

	cmd.Flags().StringVar(&options.serverURL, "server", "", "URL of a hivebus server on this machine")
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
			options.expectedNameGiven = cmd.Flags().Changed("expect-participant") // WO-519@v1
			options.participantGiven = cmd.Flags().Changed("participant")         // WO-519@v1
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
			options.expectedNameGiven = cmd.Flags().Changed("expect-participant") // WO-519@v1
			options.participantGiven = cmd.Flags().Changed("participant")         // WO-519@v1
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
	cmd.Flags().StringVar(&options.serverURL, "server", "", "URL of a hivebus server on this machine")
	cmd.Flags().StringVar(&options.sessionID, "session-id", "", "runtime session ID")
	cmd.Flags().StringVar(&options.participantID, "participant", "", // WO-519@v1
		"your name: joins the session or renews its lease, and fails when the session is under another name")
	cmd.Flags().StringVar(&options.expectedName, "expect-participant", "", // WO-519@v1
		"the name you joined with: fails when the session is under another name, without joining")
	cmd.Flags().StringVar(&options.installationID, "installation-id", "local", "installation identity")
	cmd.Flags().DurationVar(&options.leaseDuration, "lease-duration", defaultBoardroomLease, "session lease duration")
	cmd.Flags().StringVar(&options.workerToken, "worker-token", "", "worker auth token for inbox and delivery")
	cmd.Flags().BoolVar(&options.insecure, "insecure", false, "allow tokenless calls against a serve --auth-disabled server")
	cmd.Flags().BoolVar(&options.ack, "ack", false, "mark returned messages delivered")
}

// WO-153: registers the sender, then sends
func runBoardroomSay(ctx context.Context, out io.Writer, options boardroomOptions, body string) error {
	if err := options.validateSay(); err != nil {
		return err
	}
	// WO-519@v1: say joins too, and would take a session back unnoticed
	if _, err := boardroomJoinAndRead(ctx, options, options.from); err != nil {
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
	// WO-516@v1: an older server can return a name the target registered outside the rule; it is not printed
	// WO-516@v2: the rest of what say prints is what it sent, whatever the reply says
	targetAgentID := response.Message.TargetAgentID
	if !usableName(targetAgentID) {
		targetAgentID = ""
	}
	return writeJSON(out, boardroomSendOutput{
		Status:              "queued",
		MessageID:           messageID,
		SenderSessionID:     options.sessionID,
		SenderParticipantID: options.from,
		TargetParticipantID: options.to,
		TargetAgentID:       targetAgentID, // WO-516@v1
	})
}

// WO-153: prints the inbox and any acknowledged ids
func runBoardroomInbox(ctx context.Context, out io.Writer, options boardroomOptions) error {
	if err := options.validateInbox(); err != nil {
		return err
	}
	response, err := boardroomFetchAndMaybeAck(ctx, out, options, func(read boardroomInboxResponse) any {
		return boardroomInboxOutput{Status: "ok", Session: read.Session, Messages: read.Messages}
	})
	var held heldUpError        // WO-516@v1
	var taken takenSessionError // WO-519@v1
	blocked := errors.As(err, &held) || errors.As(err, &taken)
	if err != nil && len(response.Messages) == 0 && !blocked {
		return err
	}
	// WO-440: what was read is printed even when an acknowledgement failed, and the command still fails.
	if len(response.Messages) > 0 {
		return err // printed already
	}
	output := boardroomInboxOutput{
		Status:      "ok",
		Session:     response.Session,
		Messages:    response.Messages,
		MoreWaiting: response.MoreWaiting, // WO-492@v1
		LeftOut:     response.LeftOut,     // WO-516@v1
	}
	if blocked { // WO-516@v1, WO-519@v1
		output.Status, output.Error = "blocked", shortened(err.Error())
	}
	if writeErr := writeJSON(out, output); writeErr != nil {
		return writeErr
	}
	return err
}

// WO-153: message, timeout and bus failure are reported distinctly
func runBoardroomListen(ctx context.Context, out io.Writer, options boardroomOptions) error {
	if err := options.validateListen(); err != nil {
		return err
	}
	deadline := boardroomNow().Add(options.timeout)
	options.deadline = deadline // WO-445@v1: a silent bus must not hold listen past its --timeout
	for {
		response, err := boardroomFetchAndMaybeAck(ctx, out, options, func(read boardroomInboxResponse) any {
			return boardroomListenOutput{Status: "message", Session: read.Session, Messages: read.Messages}
		})
		var held heldUpError        // WO-516@v1: an older server that shows nothing is said at once, not waited on
		var taken takenSessionError // WO-519@v1: so is a session under another name
		if errors.As(err, &held) || errors.As(err, &taken) {
			_ = writeJSON(out, boardroomListenOutput{Status: "blocked", Session: response.Session, LeftOut: held.leftOut,
				MoreWaiting: response.MoreWaiting, // WO-492@v2
				Error:       shortened(err.Error())})
			return err
		}
		if err != nil && len(response.Messages) == 0 {
			_ = writeJSON(out, boardroomListenOutput{Status: "bus_down", Error: shortened(err.Error())})
			return err
		}
		if len(response.Messages) > 0 {
			// WO-440: an acknowledgement that failed must not cost the messages already read.
			return err // printed already
		}
		if !boardroomNow().Before(deadline) || options.timeout <= 0 || options.pollInterval <= 0 {
			return writeJSON(out, boardroomListenOutput{Status: "timeout", Session: response.Session,
				LeftOut: response.LeftOut}) // WO-516@v1
		}
		// WO-538@v1
		if err := pause(ctx, boardroomSleep, options.pollInterval, deadline.Sub(boardroomNow())); err != nil {
			return err
		}
	}
}

// WO-153: reads the inbox and acknowledges only when asked
// WO-521@v1: a read with messages is written to out before any of it is acknowledged, as one JSON object in two parts;
// start gives the first, without more_waiting and left_out. A read with none writes nothing.
func boardroomFetchAndMaybeAck(ctx context.Context, out io.Writer, options boardroomOptions,
	start func(boardroomInboxResponse) any) (boardroomInboxResponse, error) {
	var response boardroomInboxResponse
	var err error
	if name := strings.TrimSpace(options.participantID); name != "" {
		response, err = boardroomJoinAndRead(ctx, options, name) // WO-519@v1
	} else {
		response, err = boardroomReadInbox(ctx, options)
	}
	if err == nil && options.expectedName != "" { // WO-519@v1
		err = refuseTakenSession(response.Session, options.expectedName)
	}
	if err != nil {
		return boardroomInboxResponse{}, err
	}
	if response.Status == "" {
		response.Status = "ok"
	}
	// WO-516@v1: before anything is measured or acknowledged, so that only what can be printed counts
	full := len(response.Messages) >= olderServerRead
	leaveOutMisnamed(&response)
	emptyLongWords(&response) // WO-516@v2
	if full && response.LeftOut > 0 && len(response.Messages) == 0 {
		response.MoreWaiting = true // WO-492@v2: a blocked read has more behind it too
		return response, heldUpError{leftOut: response.LeftOut}
	}
	response.LeftOut += max(response.ServerLeftOut, 0) // WO-530@v1
	for index := range response.Messages {
		message := &response.Messages[index].Message
		// WO-519@v1: a sender is known by name; the ID of their session is not printed, whatever the server sends
		message.SenderSessionID = ""
		// WO-521@v1: only this command says that it cut; a key that an older server let grow is not printed
		message.BodyCut, message.BodyBytes = false, 0
		if len(message.TargetAnswerPublicKey) > store.MaxIDBytes {
			message.TargetAnswerPublicKey = ""
		}
	}
	// WO-521@v1: a server before this release does not say that more waits, and a full batch may have more behind it
	response.MoreWaiting = response.MoreWaiting || full
	// WO-492@v1: what is left out is not acknowledged, so a later read brings it
	if err := keepWhatPrints(&response, options.ack); err != nil {
		return boardroomInboxResponse{}, err
	}
	if len(response.Messages) == 0 {
		return response, nil
	}
	err = printRead(ctx, out, options, start(response),
		boardroomReadEnd{MoreWaiting: response.MoreWaiting, LeftOut: response.LeftOut}, response.Messages)
	return response, err // WO-440: the messages go back with the error.
}

// WO-521@v1: the end of what a read prints: what acknowledging gave, and what waits
type boardroomReadEnd struct {
	Delivered   []string `json:"delivered,omitempty"`
	MoreWaiting bool     `json:"more_waiting,omitempty"`
	LeftOut     int      `json:"left_out,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// WO-521@v1: writes one read as one JSON object in two parts: the messages, then, after acknowledging them when asked,
// the end. A message that could not be written is not acknowledged, so a later read brings it. start is the output
// without the fields of end.
func printRead(ctx context.Context, out io.Writer, options boardroomOptions, start any, end boardroomReadEnd,
	messages []boardroomMessageRecord) error {
	printed, err := encodeJSON(start)
	if err != nil {
		return err
	}
	if _, err := out.Write(bytes.TrimSuffix(printed, []byte("\n}\n"))); err != nil {
		return err
	}
	var ackErr error
	if options.ack {
		end.Delivered, ackErr = boardroomAcknowledge(ctx, options, messages)
		if ackErr != nil {
			end.Error = shortened(ackErr.Error()) // WO-440: the messages are shown, and the command still fails
		}
	}
	if printed, err = encodeJSON(end); err != nil {
		return err
	}
	if rest, found := bytes.CutPrefix(printed, []byte("{\n")); found {
		printed = append([]byte(",\n"), rest...)
	} else {
		printed = []byte("\n}\n") // the end holds nothing
	}
	if _, err := out.Write(printed); err != nil {
		return err
	}
	return ackErr
}

// WO-521@v1: marks the messages delivered, all of them within one time limit
func boardroomAcknowledge(ctx context.Context, options boardroomOptions, messages []boardroomMessageRecord) (
	[]string, error) {
	remaining := clientRequestLimit
	if !options.deadline.IsZero() {
		remaining = options.deadline.Sub(boardroomNow())
	}
	ctx, cancel := boundCall(ctx, remaining)
	defer cancel()
	delivered := make([]string, 0, len(messages))
	for _, record := range messages {
		messageID := strings.TrimSpace(record.Message.MessageID)
		if messageID == "" {
			continue
		}
		if err := boardroomDeliver(ctx, options, messageID); err != nil {
			return delivered, err
		}
		delivered = append(delivered, messageID)
	}
	return delivered, nil
}

// WO-492@v1: keeps the oldest messages that print within one read's limit, at least one, and says that more waits
// WO-521@v1: one that prints over the limit alone is shown cut
func keepWhatPrints(response *boardroomInboxResponse, ack bool) error {
	fits := func(count int) (bool, error) {
		// listen's output is the longer of the two shapes; delivered ids are only printed with --ack
		sample := boardroomListenOutput{Status: "message", Session: response.Session,
			Messages: response.Messages[:count], MoreWaiting: true, LeftOut: response.LeftOut} // WO-516@v1
		if ack {
			for _, record := range sample.Messages {
				sample.Delivered = append(sample.Delivered, record.Message.MessageID)
			}
		}
		printed, err := encodeJSON(sample)
		return len(printed) <= boardroomMaxReadBytes-boardroomErrorRoom, err
	}
	if len(response.Messages) == 0 {
		return nil
	}
	whole, err := fits(1)
	if err != nil {
		return err
	}
	if !whole {
		first := &response.Messages[0].Message
		if err := cutBody(first, func() (bool, error) { return fits(1) }); err != nil {
			return err
		}
	}
	for count := 2; count <= len(response.Messages); count++ {
		room, err := fits(count)
		if err != nil {
			return err
		}
		if !room {
			response.Messages, response.MoreWaiting = response.Messages[:count-1], true
			break
		}
	}
	return nil
}

// WO-521@v1: cuts the body to its longest start that fits, and says so and how long the whole is
func cutBody(message *boardroomAgentMessage, fits func() (bool, error)) error {
	body := message.Body
	message.BodyCut, message.BodyBytes = true, len(body)
	// a printed body is never shorter than the body, so no more than the read limit can fit
	low, high := 0, min(len(body), boardroomMaxReadBytes)
	for low < high {
		middle := (low + high + 1) / 2
		message.Body = startOf(body, middle)
		room, err := fits()
		if err != nil {
			return err
		}
		if room {
			low = middle
		} else {
			high = middle - 1
		}
	}
	message.Body = startOf(body, low)
	return nil
}

// WO-521@v1: the first length bytes of text, or fewer where that many would split a character
func startOf(text string, length int) string {
	if length >= len(text) {
		return text
	}
	for length > 0 && !utf8.RuneStart(text[length]) {
		length--
	}
	return text[:length]
}

// WO-492@v1: the start of an error's text, cut between characters
func shortened(text string) string {
	if len(text) <= boardroomMaxErrorText {
		return text
	}
	return startOf(text, boardroomMaxErrorText) + " [cut]"
}

// WO-519@v3: a reply that names no owner is not a session that may be joined or acknowledged
var errNoSessionOwner = errors.New("the server's reply does not say whose session this is")

// WO-519@v2: the server has no live session under the ID
var errNoSuchSession = errors.New("agent session not found")

// WO-519@v2: the failure as it is worded, marked as that one
type noSuchSessionError struct{ failed error }

// WO-519@v2: the words of the failure
func (err noSuchSessionError) Error() string { return err.failed.Error() }

// WO-519@v2: errors.Is finds errNoSuchSession
func (err noSuchSessionError) Is(target error) bool { return target == errNoSuchSession }

// WO-519@v3: the time a lease is counted from
func (options boardroomOptions) clock() time.Time {
	if options.now != nil {
		return options.now()
	}
	return boardroomNow()
}

// WO-153: registers the participant's session
// WO-519@v3: a renewal keeps the session's agent and sends no roles, so the server keeps those it has
func boardroomRegister(ctx context.Context, options boardroomOptions, participantID, agentID string) error {
	participantID = strings.TrimSpace(participantID)
	if participantID == "" {
		return errors.New("participant identity is required for registration")
	}
	payload := model.AgentSessionPayload{
		AgentID:        agentID,
		InstallationID: options.installationID,
		SessionID:      options.sessionID,
		ParticipantID:  participantID,
		DeliveryMode:   model.AgentDeliveryQueued,
		SessionStatus:  model.AgentSessionOnline,
		LeaseExpiresAt: options.clock().Add(options.leaseDuration).UTC().Format(time.RFC3339),
	}
	if agentID == "" {
		payload.AgentID = participantID
		payload.Capabilities, payload.Roles = []string{"boardroom_message"}, []string{"participant"}
	}
	return boardroomRequest(ctx, options, http.MethodPost, "/v0/agents/sessions/register", options.workerToken, payload, nil)
}

// WO-519@v1: reads the inbox of the command's session
func boardroomReadInbox(ctx context.Context, options boardroomOptions) (boardroomInboxResponse, error) {
	path := "/v0/agents/sessions/" + url.PathEscape(options.sessionID) + "/inbox"
	var response boardroomInboxResponse
	err := boardroomRequest(ctx, options, http.MethodGet, path, options.workerToken, nil, &response)
	response.Session.keyed = response.Session.AnswerPublicKey != ""
	response.Session.AnswerPublicKey = ""
	return response, err
}

// WO-519@v1: joins the session under this name, unless it is under another one: joining first would take it back and
// hide that. Returns the inbox as read before joining, or after it when the session was not joined yet.
func boardroomJoinAndRead(ctx context.Context, options boardroomOptions, name string) (boardroomInboxResponse, error) {
	response, readErr := boardroomReadInbox(ctx, options)
	switch {
	case readErr == nil:
		if err := refuseTakenSession(response.Session, name); err != nil {
			return boardroomInboxResponse{}, err
		}
		// WO-519@v2: a session with a key is a running answerer's; joining it would replace its key and roles
		if response.Session.ParticipantID == name && response.Session.keyed {
			return response, nil
		}
	case !errors.Is(readErr, errNoSuchSession):
		// WO-519@v2: only "no such session" is a reason to register; after any other failure the owner is not known
		return boardroomInboxResponse{}, readErr
	}
	if err := boardroomRegister(ctx, options, name, response.Session.AgentID); err != nil {
		return boardroomInboxResponse{}, err
	}
	if readErr == nil {
		return response, nil
	}
	response, err := boardroomReadInbox(ctx, options)
	if err != nil {
		return boardroomInboxResponse{}, err
	}
	if err := refuseTakenSession(response.Session, name); err != nil {
		return boardroomInboxResponse{}, err
	}
	return response, nil
}

// WO-519@v1: the command's session is under a name other than the one given to it
type takenSessionError struct{ other, own string }

// WO-519@v1: what happened and what to do about it
func (err takenSessionError) Error() string {
	return fmt.Sprintf("your session is under the name %q, not %q: something else is using your session ID. "+
		"Join with a new session ID and tell your user", err.other, err.own)
}

// WO-519@v1: refuses a session that another name has joined
func refuseTakenSession(session boardroomAgentSession, own string) error {
	if session.ParticipantID == "" {
		return errNoSessionOwner // WO-519@v3: whose session it is must be known before anything is written
	}
	if session.ParticipantID == own {
		return nil
	}
	other := session.ParticipantID
	if !model.ValidName(other) { // an older server can hold a name that is not safe to print
		other = "another name"
	}
	return takenSessionError{other: other, own: own}
}

// WO-153: marks one message delivered
func boardroomDeliver(ctx context.Context, options boardroomOptions, messageID string) error {
	payload := struct {
		SessionID string `json:"session_id"`
	}{SessionID: options.sessionID}
	path := "/v0/agents/messages/" + url.PathEscape(messageID) + "/deliver"
	return boardroomRequest(ctx, options, http.MethodPost, path, options.workerToken, payload, nil)
}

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
	// WO-445@v1: every call ends; listen's calls also within what is left of its wait
	remaining := clientRequestLimit
	if !options.deadline.IsZero() {
		remaining = options.deadline.Sub(boardroomNow())
	}
	ctx, cancel := boundCall(ctx, remaining)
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
	client := options.client
	if client == nil {
		client = boardroomHTTPClient
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("boardroom %s %s: %w", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()

	responseBody, err := readReply(response.Body) // WO-445@v1
	if err != nil {
		return err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		failed := fmt.Errorf("boardroom %s %s failed: status %d: %s", method, path, response.StatusCode,
			shortened(strings.TrimSpace(string(responseBody)))) // WO-492@v1: a server's words are cut
		var refusal struct {
			Error string `json:"error"`
		}
		// WO-519@v3: only the server's plain words; a 404 from anything else does not say the session is missing
		if response.StatusCode == http.StatusNotFound && json.Unmarshal(responseBody, &refusal) == nil &&
			refusal.Error == store.ErrAgentSessionNotFound.Error() {
			return noSuchSessionError{failed} // WO-519@v2
		}
		return failed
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
	options.expectedName = strings.TrimSpace(options.expectedName) // WO-519@v1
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
	case !model.ValidName(options.from): // WO-516@v1
		return nameRefusal("from")
	case !model.ValidName(options.to): // WO-516@v1
		return nameRefusal("to")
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
	if options.serverURL == "" {
		return errors.New("server is required")
	}
	if err := boardroomCheckServer(options.serverURL); err != nil {
		return err
	}
	switch {
	case options.sessionID == "":
		return errors.New("session-id is required")
	case !model.ValidName(options.sessionID): // WO-516@v1: the server refuses it; an older one would take it
		return nameRefusal("session-id")
	case options.participantID != "" && !model.ValidName(options.participantID): // WO-516@v1
		return nameRefusal("participant")
	case options.participantGiven && options.participantID == "": // WO-519@v1: nobody would be joined
		return errors.New("--participant was given without a name")
	case options.expectedNameGiven && options.expectedName == "": // WO-519@v1: nothing would be checked
		return errors.New("--expect-participant was given without a name")
	case options.participantID != "" && options.expectedName != "" && options.participantID != options.expectedName:
		return errors.New("participant and expect-participant name different participants") // WO-519@v3
	case options.expectedName != "" && !model.ValidName(options.expectedName): // WO-519@v1
		return nameRefusal("expect-participant")
	case options.leaseDuration <= 0:
		return errors.New("lease-duration must be positive")
	case !options.insecure && options.workerToken == "":
		return errors.New("worker-token is required (or pass --insecure for a serve --auth-disabled server)")
	default:
		return nil
	}
}

// WO-153: refuses a server address that does not name this machine, before anything is sent.
func boardroomCheckServer(server string) error {
	endpoint, err := askServerEndpoint(server, "")
	if err != nil {
		return err
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return err
	}
	if !loopback.Host(parsed.Hostname()) {
		return errBoardroomOtherMachine
	}
	return nil
}

// WO-153: a client that cannot leave this machine: every request names it, a proxy is used only if the proxy
// runs here, no connection is opened elsewhere and no redirect is followed.
func newBoardroomClient(proxyFor func(*http.Request) (*url.URL, error)) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = func(request *http.Request) (*url.URL, error) {
		if !loopback.Host(request.URL.Hostname()) {
			return nil, errBoardroomOtherMachine
		}
		proxy, err := proxyFor(request)
		if err != nil || proxy == nil || !loopback.Host(proxy.Hostname()) {
			return nil, nil
		}
		return proxy, nil
	}
	dialer := &net.Dialer{Timeout: boardroomDialLimit, KeepAlive: boardroomDialLimit, Control: refuseOtherMachines}
	transport.DialContext = dialer.DialContext
	return outbound.Client(transport) // WO-482@v1
}

// WO-153: the last stop, on the resolved address: no connection is opened to another machine.
func refuseOtherMachines(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if !loopback.Host(host) {
		return errBoardroomOtherMachine
	}
	return nil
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
