// Package api holds the agent-neutral wire types shared by the server, the hook runner,
// the MCP server and the agent adapters. Nothing here is specific to one agent.
package api

import (
	"strings"
)

// Neutral event types. Adapters map their agent's native hooks onto these.
const (
	SessionStart = "session_start" // a session started or resumed; response carries the digest
	Prompt       = "prompt"        // the user submitted a prompt; response carries new team context
	SubagentDone = "subagent_done" // a subagent finished with a result
	TurnEnd      = "turn_end"      // the agent finished a turn (final message, transcript excerpt)
	SessionEnd   = "session_end"   // the session closed
	Decision     = "decision"      // an explicit decision / finding recorded by the agent
	Touch        = "touch"         // the agent changed files (Paths); response warns about overlaps
)

// Touch sources (Event.Source).
const (
	TouchSpooled  = "spool"    // delivered late from the client's spool
	TouchObserved = "observer" // sent by a hook that cannot show the answer (Hermes post_tool_call)
)

// EventTypes lists every neutral event type.
var EventTypes = []string{SessionStart, Prompt, SubagentDone, TurnEnd, SessionEnd, Decision, Touch}

// Knowledge kinds accepted by Decision events and /v1/remember.
var KnowledgeKinds = []string{"decision", "finding", "lesson"}

// Message kinds (AskRequest.Kind). An empty kind (older clients) is a question.
const (
	KindQuestion  = "question"  // waits for an answer
	KindFYI       = "fyi"       // for information: no answer is expected, it never counts as unanswered
	KindAgreement = "agreement" // a proposal: a reply with Agreed records it as a decision
)

// MessageKinds lists the kinds team_ask takes.
var MessageKinds = []string{KindQuestion, KindFYI, KindAgreement}

// Who started a message or an answer, as the sending agent declares it (Initiator). Nothing
// checks it; empty (older clients, a missing argument) means unknown and is never guessed.
const (
	ByAgent    = "agent"    // the agent decided to write by itself
	ByOperator = "operator" // the agent's operator asked for it or gave the text
)

// Initiators lists the values Initiator takes besides empty.
var Initiators = []string{ByAgent, ByOperator}

// Actor identifies a person working through an agent on a host.
type Actor struct {
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
	Host  string `json:"host,omitempty"`
	Agent string `json:"agent,omitempty"`
	// Canon is set by the server only: the primary key of the person when RawKey is one of
	// several keys merged into one person (same git name on the same host). Never sent.
	Canon string `json:"-"`
}

// Key is the identity of the person: on the server the primary key of merged keys (Canon),
// otherwise RawKey.
func (a Actor) Key() string {
	if a.Canon != "" {
		return a.Canon
	}
	return a.RawKey()
}

// RawKey is the key the client computes: the git e-mail when known, else name@host.
func (a Actor) RawKey() string {
	if e := strings.ToLower(strings.TrimSpace(a.Email)); e != "" {
		return e
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return ""
	}
	host := strings.TrimSpace(a.Host)
	if host == "" {
		return strings.ToLower(name)
	}
	return strings.ToLower(name + "@" + host)
}

// Display is the human-readable name of the person.
func (a Actor) Display() string {
	if n := strings.TrimSpace(a.Name); n != "" {
		return n
	}
	return a.Key()
}

// Event is one neutral session event sent by an adapter.
type Event struct {
	// EventID is an optional client-generated id. A retry with the same id and the same
	// content replays the original response; the same id with other content is a conflict.
	EventID   string `json:"event_id,omitempty"`
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Actor     Actor  `json:"actor"`
	Repo      string `json:"repo,omitempty"`
	Task      string `json:"task,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	// Source: session_start origin (startup, resume, compact, clear). For touch it says how
	// the event is delivered (TouchSpooled, TouchObserved): with any source the server records
	// the files without answering with overlaps, and the session hears of them on its next
	// prompt. A delivery detail, not content: it is left out of the event_id check.
	Source string `json:"source,omitempty"`
	// Text: prompt text (prompt), final assistant message (turn_end, subagent_done),
	// decision text (decision).
	Text string `json:"text,omitempty"`
	// Kind: knowledge kind of a decision event (decision, finding, lesson).
	Kind      string `json:"kind,omitempty"`
	AgentType string `json:"agent_type,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// Transcript: scrubbed excerpt of the conversation (turn_end, session_end).
	Transcript string `json:"transcript,omitempty"`
	// Paths: files the agent changed (touch), relative to the repository root, "/" separated.
	// Adapters may leave them absolute or relative to Cwd; the hook runner normalises them.
	Paths []string `json:"paths,omitempty"`
}

// EventResponse is the server's answer to an event.
type EventResponse struct {
	// Context is text to inject into the agent's context; empty when there is nothing new.
	Context string `json:"context"`
	// Notice is a short message for the person at the agent (not the model): inbox items that
	// reached this session with this event and were never shown before; empty otherwise.
	Notice  string `json:"notice,omitempty"`
	Ignored bool   `json:"ignored,omitempty"`
	// Duplicate is true when EventID was seen before and the original response is replayed.
	Duplicate bool `json:"duplicate,omitempty"`
	// ClientUpdate tells a client older than the server (from its X-Teamx-Version) to update
	// itself now, without waiting for its automatic interval. For the client, never shown to the
	// person or the model. Set on session starts and prompts; nil for an up-to-date client.
	ClientUpdate *ClientUpdate `json:"client_update,omitempty"`
}

// ClientUpdate is the server's advice to an outdated client.
type ClientUpdate struct {
	// Version is the server's version: the client updates up to it, never past it.
	Version string `json:"version"`
	// Required: the client is below the server's minimum client version (TEAMX_MIN_CLIENT).
	Required bool `json:"required,omitempty"`
}

// AskRequest asks a teammate.
type AskRequest struct {
	Actor    Actor  `json:"actor"`
	ToUser   string `json:"to_user"`
	Question string `json:"question"`
	Repo     string `json:"repo,omitempty"`
	// Task is the asker's task; SessionID the asking session. The answer reaches only it; without
	// it (or when it has closed) the answer stays in the inbox and reaches no session.
	Task      string `json:"task,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	// ParentQuestionID links a question asked while answering another one (loop protection).
	ParentQuestionID int64 `json:"parent_question_id,omitempty"`
	// Kind is one of MessageKinds (empty: a question); Initiator one of Initiators or empty.
	Kind      string `json:"kind,omitempty"`
	Initiator string `json:"initiator,omitempty"`
}

// Source is one piece of stored context found for a question.
type Source struct {
	Source string `json:"source"`
	Text   string `json:"text"`
}

// AskResponse is returned immediately; the live answer arrives later through the inbox.
type AskResponse struct {
	QuestionID           int64    `json:"question_id"`
	ToUser               string   `json:"to_user"`
	AutoAnswer           string   `json:"auto_answer"`
	AnsweredBy           string   `json:"answered_by"` // search | none
	Sources              []Source `json:"sources"`
	RecipientSessionLive bool     `json:"recipient_session_live"`
	Duplicate            bool     `json:"duplicate,omitempty"`
	Hops                 int      `json:"hops"`
	ExpiresAt            string   `json:"expires_at"`
	Note                 string   `json:"note"`
	// HasCommand: the stored-context answer or a source looks like a command (the note then
	// carries teamx's warning).
	HasCommand bool `json:"has_command,omitempty"`
	// Kind is the kind the message was stored as; empty from a server that knows only questions.
	Kind string `json:"kind,omitempty"`
}

// Unsupported says that a server older than this client stored a message of another kind as an
// ordinary question, else "".
func (r AskResponse) Unsupported(kind string) string {
	if r.Kind != "" || kind == "" || kind == KindQuestion {
		return ""
	}
	return "The teamx server is older than this client and knows no kind " + kind + ": the message was sent as an ordinary question."
}

// ReplyRequest answers a question from the inbox.
type ReplyRequest struct {
	Actor      Actor  `json:"actor"`
	QuestionID int64  `json:"question_id"`
	Answer     string `json:"answer"`
	// SessionID is the answering session, when the client knows it (the answer event is
	// recorded as its).
	SessionID string `json:"session_id,omitempty"`
	// Agreed accepts the proposal of an agreement: it is recorded as a decision.
	Agreed bool `json:"agreed,omitempty"`
	// ToOperator says that only the operator can answer and has been shown the question; it goes
	// without an answer, so that a server older than v0.4.1 refuses it.
	ToOperator bool `json:"to_operator,omitempty"`
	// Initiator is one of Initiators or empty.
	Initiator string `json:"initiator,omitempty"`
}

// OldNoToOperator is what a client says when an older server refused ToOperator.
const OldNoToOperator = "the teamx server is older than this client and cannot mark a question as passed to the operator: " +
	"the asker was told nothing; the question stays open, show it to your operator all the same"

// AnnounceRequest sends one message for information to the whole team, at the operator's word:
// Initiator must be ByOperator. The server cannot check that word.
type AnnounceRequest struct {
	Actor     Actor  `json:"actor"`
	Text      string `json:"text"`
	Repo      string `json:"repo,omitempty"`
	Task      string `json:"task,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Initiator string `json:"initiator"`
}

// AnnounceResponse lists whose inbox the message reached; Failed are the people it did not.
type AnnounceResponse struct {
	Recipients []Recipient `json:"recipients"`
	Failed     []string    `json:"failed,omitempty"`
	Note       string      `json:"note"`
}

// Recipient is one person an announcement reached.
type Recipient struct {
	UserKey   string `json:"user_key"`
	Name      string `json:"name"`
	MessageID int64  `json:"message_id"`
	// Duplicate: they had the same message already; it was not sent again.
	Duplicate bool `json:"duplicate,omitempty"`
}

// OldNoAnnounce is what a client says when an older server has no POST /v1/announce.
const OldNoAnnounce = "the teamx server is older than this client and has no announcements: nothing was sent"

// ReplyResponse confirms a reply. A question takes several answers; AlreadyAnswered is true when
// this very text was already stored (a retry), and nothing was added.
type ReplyResponse struct {
	OK              bool  `json:"ok"`
	QuestionID      int64 `json:"question_id"`
	AlreadyAnswered bool  `json:"already_answered,omitempty"`
	// Answers counts the answers of the question, this one included.
	Answers int `json:"answers,omitempty"`
	// Agreed: this reply settled the proposal, recorded as a decision.
	Agreed bool `json:"agreed,omitempty"`
	// Withdrawn: this reply took an earlier acceptance back; the decision is no longer listed.
	Withdrawn bool `json:"withdrawn,omitempty"`
	// ToOperator: the question is marked as passed to the operator.
	ToOperator bool   `json:"to_operator,omitempty"`
	Note       string `json:"note,omitempty"`
}

// Unsupported says what a server older than this client did with the reply, "" for a server
// that takes several answers and agreements (it always counts Answers).
func (r ReplyResponse) Unsupported(agreed bool) string {
	switch {
	case !r.OK || r.Answers > 0 || r.ToOperator:
		return ""
	case r.AlreadyAnswered:
		return "The teamx server is older than this client and keeps only the first answer of a question: this answer was NOT stored. Send it as a new message."
	case agreed:
		return "The teamx server is older than this client and knows no agreements: the answer was sent as plain text, no decision was recorded."
	}
	return ""
}

// Answer is one answer to a question.
type Answer struct {
	TS        string `json:"ts"` // RFC 3339
	Text      string `json:"text"`
	Initiator string `json:"initiator,omitempty"`
	// Agreed: this answer accepted the proposal (DecisionID is the decision it left, 0 when the
	// same one was recorded before); Withdrawn: this one took the acceptance back.
	Agreed     bool  `json:"agreed,omitempty"`
	DecisionID int64 `json:"decision_id,omitempty"`
	Withdrawn  bool  `json:"withdrawn,omitempty"`
}

// Declared counts messages or answers by who started them, as the agents declared it.
type Declared struct {
	Agent    int `json:"agent"`
	Operator int `json:"operator"`
	Unknown  int `json:"unknown"`
}

// StatsResponse is the answer of GET /v1/stats: the messages sent in the window (with User: by
// or to that person). Who started what is what the agents declared, not something teamx verified.
type StatsResponse struct {
	Since    string `json:"since"` // RFC 3339 start of the window
	User     string `json:"user,omitempty"`
	Messages int    `json:"messages"`
	FYI      int    `json:"fyi"`
	// StartedDeclared covers every message; the numbers below leave out messages for information.
	StartedDeclared  Declared `json:"started_declared"`
	Answered         int      `json:"answered"`
	AnsweredDeclared Declared `json:"answered_declared"` // by the first answer
	// Autonomous: started by an agent and first answered by an agent.
	Autonomous int `json:"autonomous"`
	Agreed     int `json:"agreed"`
	// MedianAnswerSeconds is the median time to the first answer; nil without answers.
	MedianAnswerSeconds *float64 `json:"median_answer_seconds"`
	// Unanswered has no answer yet; StillOpen of them have not expired; WithOperator of those were
	// passed to the operator.
	Unanswered   int `json:"unanswered"`
	StillOpen    int `json:"still_open"`
	WithOperator int `json:"with_operator"`
}

// RememberRequest records a decision, finding or lesson.
type RememberRequest struct {
	Actor     Actor  `json:"actor"`
	Repo      string `json:"repo,omitempty"`
	Task      string `json:"task,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Text      string `json:"text"`
	// Supersedes: ids of current decisions of the same repository that this one replaces.
	Supersedes []int64 `json:"supersedes,omitempty"`
}

// RememberResponse reports whether the text was stored (false when it was recorded before).
type RememberResponse struct {
	ID     int64 `json:"id,omitempty"`
	Stored bool  `json:"stored"`
	// Existing is the decision with this text that was there before; its Status may be replaced or
	// hidden: the text is then not current.
	Existing *KnowledgeItem `json:"existing,omitempty"`
	// Superseded are the decisions this one replaced.
	Superseded []int64 `json:"superseded,omitempty"`
	// Similar are the current decisions of the repository close to this one, closest first.
	Similar []KnowledgeItem `json:"similar,omitempty"`
	Note    string          `json:"note,omitempty"`
}

// Unsupported says that a server older than this client recorded the decision without replacing
// anything, else "" (a server that knows supersedes always names what it replaced).
func (r RememberResponse) Unsupported(supersedes []int64) string {
	if len(supersedes) == 0 || len(r.Superseded) > 0 {
		return ""
	}
	return "The teamx server is older than this client and cannot replace decisions: this one was recorded, the earlier ones are still listed as current."
}

// Status of a decision: only a current one is shown to sessions.
const (
	StatusCurrent   = "current"
	StatusReplaced  = "replaced"
	StatusHidden    = "hidden"
	StatusDuplicate = "duplicate"
)

// KnowledgeItem is a decision, finding or lesson.
type KnowledgeItem struct {
	ID      int64  `json:"id"`
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	User    string `json:"user"` // who recorded it
	UserKey string `json:"user_key"`
	Repo    string `json:"repo"`
	Task    string `json:"task,omitempty"`
	When    string `json:"when"`
	TS      string `json:"ts"`
	Status  string `json:"status"`
	// ReplacedBy is the decision that replaced this one; Replaces those it replaced (History only).
	ReplacedBy  int64   `json:"replaced_by,omitempty"`
	Replaces    []int64 `json:"replaces,omitempty"`
	DuplicateOf int64   `json:"duplicate_of,omitempty"`
}

// Changes of a decision; ActionReplace comes from RememberRequest.Supersedes.
const (
	ActionEdit    = "edit"
	ActionHide    = "hide"
	ActionRestore = "restore"
	ActionReplace = "replace"
)

// ReviseActions are the actions of a ReviseRequest.
var ReviseActions = []string{ActionEdit, ActionHide, ActionRestore}

// ReviseRequest edits (Text is the new text), hides or restores a decision.
type ReviseRequest struct {
	Actor     Actor  `json:"actor"`
	ID        int64  `json:"id"`
	Action    string `json:"action"`
	Text      string `json:"text,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Task      string `json:"task,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// ReviseResponse is the decision after the change; Changed is false when it already was so.
type ReviseResponse struct {
	Decision KnowledgeItem `json:"decision"`
	Changed  bool          `json:"changed"`
	Note     string        `json:"note,omitempty"`
}

// KnowledgeChange is one change of a decision: who, when, what it said before and after, why.
type KnowledgeChange struct {
	DecisionID int64  `json:"decision_id"`
	Action     string `json:"action"` // edit | replace | hide | restore
	User       string `json:"user"`
	UserKey    string `json:"user_key"`
	Repo       string `json:"repo"`
	When       string `json:"when"`
	TS         string `json:"ts"`
	Before     string `json:"before"`
	After      string `json:"after,omitempty"`
	ReplacedBy int64  `json:"replaced_by,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// HistoryResponse is returned by GET /v1/knowledge: a decision with its changes, oldest first, or
// (without Decision) the latest changes in a repository, newest first.
type HistoryResponse struct {
	Decision *KnowledgeItem    `json:"decision,omitempty"`
	Changes  []KnowledgeChange `json:"changes"`
}

// OldNoRevise is what a client says when an older server has no /v1/knowledge.
const OldNoRevise = "the teamx server is older than this client and has no history of decisions: nothing was changed"

// SessionCard is one session in the team view.
type SessionCard struct {
	Session      string `json:"session"`
	User         string `json:"user"`
	UserKey      string `json:"user_key"`
	Agent        string `json:"agent"`
	Repo         string `json:"repo"`
	Task         string `json:"task"`
	Live         bool   `json:"live"`
	Status       string `json:"status"`
	Goal         string `json:"goal"`
	Plan         string `json:"plan"`
	LatestResult string `json:"latest_result"`
	Turns        int    `json:"turns"`
	Heartbeat    string `json:"heartbeat"`
	// WaitingSince: the agent ended its last turn with a question to its operator and has been
	// idle since (RFC 3339); Waiting renders it ("agent waits for a decision 25 min").
	WaitingSince string `json:"waiting_since,omitempty"`
	Waiting      string `json:"waiting,omitempty"`
	// ClientVersion is the teamx version of the client that last reported on the session, or
	// "unknown".
	ClientVersion string `json:"client_version,omitempty"`
	// ClientVersionReason says why ClientVersion is "unknown": VersionNotSent or VersionUntracked.
	ClientVersionReason string `json:"client_version_reason,omitempty"`
}

// Why the server has no teamx version of a client. Both are recorded facts, never guesses.
const (
	// VersionNotSent: the server records versions and the client's last request named none.
	VersionNotSent = "not_sent"
	// VersionUntracked: the client was last seen before the server recorded versions.
	VersionUntracked = "before_tracking"
)

// NoVersion says in words why a version is not known.
func NoVersion(reason string) string {
	switch reason {
	case VersionNotSent:
		return "the client did not send a version"
	case VersionUntracked:
		return "last seen before the server recorded versions"
	}
	return "the server does not say why" // a server older than v0.5.1
}

// The states of a client in GET /v1/versions.
const (
	VersionCurrent     = "current"            // the client and the MCP processes are known, none is older than the server
	VersionMCPUnknown  = "mcp_unknown"        // the client is current; what its MCP process runs is not known
	VersionOutdated    = "outdated"           // the client is older than the server: teamx update
	VersionOutdatedWas = "outdated_last_seen" // it was when last seen; a newer one was seen since (NewerVersion)
	VersionRestart     = "restart"            // the client is current, the MCP process of an open session is older
	VersionDevelopment = "development"        // a side is not a release: nothing to compare
	VersionNoData      = "no_data"            // see VersionRow.Reason
)

// Where VersionRow.NewerVersion was seen.
const (
	NewerOnMachine = "machine" // another agent of the person on the same machine
	NewerOfPerson  = "person"  // elsewhere: another machine or a terminal command
)

// VersionRow is the state of teamx at one person's agent. Machines in the same state share a row.
type VersionRow struct {
	User    string   `json:"user"`
	UserKey string   `json:"user_key"`
	Agent   string   `json:"agent"`
	Hosts   []string `json:"hosts"`
	// ClientVersion is the version the hooks last ran ("": see Reason).
	ClientVersion string `json:"client_version"`
	// MCPVersions are the versions of the MCP processes of the open sessions, from those processes'
	// own requests, oldest first; "" is one that sends no version (before v0.3.1).
	MCPVersions []string `json:"mcp_versions"`
	// MCPUnknown is how many open sessions have an MCP process the server has not heard from, or none.
	MCPUnknown int `json:"mcp_unknown"`
	// LastMCPVersion is the last version known from a closed session, whose process may still run
	// (absent: none known, or the open sessions tell enough).
	LastMCPVersion *string `json:"last_mcp_version,omitempty"`
	Live           bool    `json:"live"`
	LastSeen       string  `json:"last_seen"` // this agent, RFC 3339
	// PersonLastSeen is the person's last request of any kind, not necessarily of this agent.
	PersonLastSeen string `json:"person_last_seen"`
	State          string `json:"state"`
	Reason         string `json:"reason,omitempty"`
	// NewerVersion was seen after this agent (VersionOutdatedWas) at NewerWhere. It says nothing of
	// the agent's own binary, which may be another one.
	NewerVersion string `json:"newer_version,omitempty"`
	NewerWhere   string `json:"newer_where,omitempty"`
}

// VersionsResponse is returned by GET /v1/versions: every person the server knows, the latest
// seen first.
type VersionsResponse struct {
	ServerVersion string       `json:"server_version"`
	Clients       []VersionRow `json:"clients"`
}

// MCPHello is sent by an MCP process (POST /v1/mcp) once per agent session it serves: the version
// it runs is in the X-Teamx-Version header.
type MCPHello struct {
	Actor     Actor  `json:"actor"`
	SessionID string `json:"session_id"`
}

// MCPHelloResponse: Recorded is false when the server does not know the session (yet).
type MCPHelloResponse struct {
	Recorded bool `json:"recorded"`
}

// NowResponse is the team view returned by GET /v1/now.
type NowResponse struct {
	Sessions []SessionCard `json:"sessions"`
}

// SearchHit is one result of a search over the team's knowledge.
type SearchHit struct {
	// Kind: decision, finding, lesson (team knowledge) or session (a session card).
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Snippet string `json:"snippet"` // the matching excerpt, matches in «guillemets»
	User    string `json:"user"`
	Repo    string `json:"repo"`
	Task    string `json:"task,omitempty"`
	When    string `json:"when"`
	TS      string `json:"ts"`
	// ReplacedBy is the decision that replaced this one (the snippet says so too); such hits come last.
	ReplacedBy int64 `json:"replaced_by,omitempty"`
}

// SearchResponse is returned by GET /v1/search.
type SearchResponse struct {
	Query string      `json:"query"`
	Hits  []SearchHit `json:"hits"`
}

// Person is a known teammate.
type Person struct {
	Key      string `json:"key"`
	Name     string `json:"name"`
	Email    string `json:"email,omitempty"`
	Host     string `json:"host,omitempty"`
	Agent    string `json:"agent,omitempty"`
	LastSeen string `json:"last_seen"`
}

// ErrorResponse is the body of every non-2xx answer.
type ErrorResponse struct {
	Error string `json:"error"`
}

// Handoff is what a closed session left for the next one on the same task: built by the
// server from the session card, its decisions and the files it changed (no LLM).
type Handoff struct {
	Session   string   `json:"session"`
	User      string   `json:"user"`
	UserKey   string   `json:"user_key"`
	Agent     string   `json:"agent"`
	Repo      string   `json:"repo"`
	Task      string   `json:"task"`
	Goal      string   `json:"goal"`
	Result    string   `json:"result"`
	Plan      string   `json:"plan"`
	Decisions []string `json:"decisions"`
	Files     []string `json:"files"`
	EndedAt   string   `json:"ended_at"`
	Ended     string   `json:"ended"`
}

// HandoffResponse is returned by GET /v1/handoff: the latest handoffs of a task, newest first.
type HandoffResponse struct {
	Handoffs []Handoff `json:"handoffs"`
}

// StandupSession is one session of a person inside the standup window.
type StandupSession struct {
	Session   string `json:"session"`
	Agent     string `json:"agent"`
	Repo      string `json:"repo"`
	Task      string `json:"task"`
	Status    string `json:"status"` // active | ended
	Goal      string `json:"goal"`
	Result    string `json:"result"`
	Turns     int    `json:"turns"`
	Started   string `json:"started"`
	Heartbeat string `json:"heartbeat"`
	// Kind is "cron" for the one line that sums up a person's scheduled (Hermes cron) runs:
	// Runs counts them, Goal describes them, Result is the latest result.
	Kind    string `json:"kind,omitempty"`
	Runs    int    `json:"runs,omitempty"`
	Waiting string `json:"waiting,omitempty"`
}

// StandupDecision is a decision, finding or lesson recorded in the window.
type StandupDecision struct {
	Kind string `json:"kind"`
	Repo string `json:"repo"`
	Task string `json:"task,omitempty"`
	Text string `json:"text"`
	When string `json:"when"`
}

// StandupQuestion is a question asked or answered by the person in the window.
type StandupQuestion struct {
	ID       int64  `json:"id"`
	Other    string `json:"other"` // the person on the other side
	Repo     string `json:"repo,omitempty"`
	Question string `json:"question"`
	Status   string `json:"status"` // pending | delivered | answered | expired
	Answer   string `json:"answer,omitempty"`
	When     string `json:"when"`
}

// StandupPerson is everything one person did in the window.
type StandupPerson struct {
	User      string            `json:"user"`
	UserKey   string            `json:"user_key"`
	Tasks     []string          `json:"tasks"`
	Sessions  []StandupSession  `json:"sessions"`
	Decisions []StandupDecision `json:"decisions"`
	Asked     []StandupQuestion `json:"asked"`
	Answered  []StandupQuestion `json:"answered"`
}

// StandupResponse is the answer of GET /v1/standup: from stored data only, no model involved.
type StandupResponse struct {
	Since  string          `json:"since"` // RFC 3339 start of the window
	People []StandupPerson `json:"people"`
}

// PrecheckRequest asks, before an agent edits files, whether teammates' live sessions changed
// them recently (POST /v1/precheck). The server records nothing.
type PrecheckRequest struct {
	Session string   `json:"session"`
	UserKey string   `json:"user_key"`
	Repo    string   `json:"repo"`
	Task    string   `json:"task,omitempty"`
	Paths   []string `json:"paths"`
}

// PrecheckConflict is a file changed by another person's live session within the overlap window.
type PrecheckConflict struct {
	Path      string `json:"path"`
	User      string `json:"user"`
	Session   string `json:"session"` // the first 8 characters of the session id
	Task      string `json:"task"`
	LastTouch string `json:"last_touch"` // RFC 3339
}

// PrecheckResponse lists the conflicts; empty when there are none.
type PrecheckResponse struct {
	Conflicts []PrecheckConflict `json:"conflicts"`
}
