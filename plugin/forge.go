package plugin

import (
	"time"

	"github.com/sideways-works/plugkit/exchange"
)

// KindForge is a plugin that knows where code lives: a git host's
// API (proposed changes, commit statuses, comments) or a plain git server.
const KindForge = "forge"

// CallLinks, shared with correlators, answers a forge's web links too.
const (
	CallIdentify = "identify"
	CallChanges  = "changes"
	CallStatus   = "status"
	CallStatuses = "statuses"
	CallComment  = "comment"
	CallSubject  = "subject"
	// CallClose closes a change a train landed, with a comment naming the commit it landed as.
	CallClose = "close"
)

var ForgeCalls = []string{CallIdentify, CallChanges, CallStatus, CallStatuses, CallComment, CallSubject, CallClose, CallLinks}

// CallPurposes is the one purpose whose token each call's requests may carry. None carries the
// read token: it is git's credential, the only one a task running a proposed change may hold.
var CallPurposes = map[string]string{
	CallChanges:  PurposeChanges,
	CallStatus:   PurposeReport,
	CallStatuses: PurposeReport,
	CallComment:  PurposeReport,
	CallSubject:  PurposeReport,
	CallClose:    PurposeReport,
}

const (
	CapChanges  = "changes"
	CapStatuses = "statuses"
	// CapComment keeps one comment on a proposed change.
	CapComment = "comment"
	CapDraft   = "draft"
	CapLabels  = "labels"
	// CapReadySince says when a change last became ready for review.
	CapReadySince = "ready_since"
	// CapForks tells a change from a fork apart from one of the same repository; without it
	// every change counts as a fork.
	CapForks = "forks"
	// CapHeadRef fetches a change's head by a ref of its own on the code remote.
	CapHeadRef = "head_ref"
	// CapLand tells each change's title and author and closes a change: what a train needs to land
	// changes as commits of their own.
	CapLand = "land"
)

// FilterCapabilities is the capability each pull request filter needs: one the forge can't
// answer fails the config, since leaving it out would run changes the run means to skip.
var FilterCapabilities = map[string]string{
	"draft":          CapDraft,
	"labels":         CapLabels,
	"labels_without": CapLabels,
	"once_per_ready": CapReadySince,
}

// Only a change known to come from the same repository as the code runs: unknown counts as a
// fork.
const (
	FromSame    = "same"
	FromFork    = "fork"
	FromUnknown = "unknown"
)

// A forge maps the core's states of a commit status to its host's names (describe's
// states).
const (
	StatePending = "pending"
	StateSuccess = "success"
	StateFailure = "failure"
	StateError   = "error"
)

var States = []string{StatePending, StateSuccess, StateFailure, StateError}

type ForgeDescription struct {
	// APIHosts are the hosts besides the code remote's that requests may go to, as
	// scheme://host[:port]; the config must name each again before any request goes there.
	APIHosts []string `json:"api_hosts,omitempty"`
	// RequestHeaders may be set as literals; the core refuses any other, and always
	// Authorization, Cookie, Host and Proxy-*: a credential goes only where the core puts it.
	RequestHeaders  []string   `json:"request_headers,omitempty"`
	ResponseHeaders []string   `json:"response_headers,omitempty"`
	Auth            *ForgeAuth `json:"auth,omitempty"`
	// Purposes are those the forge needs a token for (read, changes, report); the store's
	// belongs to the store.
	Purposes []string          `json:"purposes,omitempty"`
	GitUser  string            `json:"git_user,omitempty"`
	Limits   *ForgeLimits      `json:"limits,omitempty"`
	States   map[string]string `json:"states,omitempty"`
	// Accelerators name, per runner, a CI resource of the host's that notices a new change sooner
	// than the sweep; the runner reads the settings, the core doesn't.
	Accelerators map[string]map[string]any `json:"accelerators,omitempty"`
	// Fallback sets a status per core state, {commit}, {context}, {text} and {url} filled in when
	// the pipeline is made: a hook reporting a broken build sends it without pipelinegen.
	Fallback map[string]HTTPRequest `json:"fallback,omitempty"`
}

// ForgeAuth puts a token in Header, after Scheme and a space when there is one
// (Authorization: Bearer <token>, PRIVATE-TOKEN: <token>).
type ForgeAuth = exchange.Auth

type ForgeLimits struct {
	StatusTextMax int  `json:"status_text_max,omitempty"`
	CommentMax    int  `json:"comment_max,omitempty"`
	Markdown      bool `json:"markdown,omitempty"`
	Mermaid       bool `json:"mermaid,omitempty"`
}

// ExchangeRequest is one round of a forge call. A forge keeps no state between rounds:
// each carries the call's arguments again and every response of every round before it.
type ExchangeRequest = exchange.Request

// Round is a forge's answer to one round: requests for the core to send, or Done with the
// call's answer.
type Round = exchange.Round

type HTTPRequest = exchange.HTTPRequest

// HTTPAuth names the purpose whose token a request carries; it must be the call's
// (CallPurposes).
type HTTPAuth = exchange.HTTPAuth

// HTTPResponse is the host's answer to one request, after the core's retries.
type HTTPResponse = exchange.HTTPResponse

type IdentifyArgs struct {
	Remote string `json:"remote"`
}

type Identity struct {
	Mine       bool   `json:"mine"`
	Repository string `json:"repository,omitempty"`
	Web        string `json:"web,omitempty"`
	GitRemote  string `json:"git_remote,omitempty"`
	// HeadRef is the ref a change's head is fetched by, {id} its number (refs/pull/{id}/head);
	// empty fetches the head branch and checks the commit.
	HeadRef string `json:"head_ref,omitempty"`
}

// ChangesArgs ask for the open changes onto a base branch. Filters are a hint the forge may
// narrow its listing with; the core applies them again to whatever comes back.
type ChangesArgs struct {
	Base    string         `json:"base"`
	Filters ChangesFilters `json:"filters"`
}

type ChangesFilters struct {
	Draft         *bool    `json:"draft,omitempty"`
	Labels        []string `json:"labels,omitempty"`
	LabelsWithout []string `json:"labels_without,omitempty"`
	Head          string   `json:"head,omitempty"`
	// ReadySince asks for each change's ready_since, only for a run that tests a change once per
	// ready, since telling it may cost a request per change.
	ReadySince bool `json:"ready_since,omitempty"`
}

type ChangesAnswer struct {
	Changes []Change `json:"changes"`
}

type Change struct {
	ID         string   `json:"id"`
	Number     int      `json:"number"`
	Base       string   `json:"base"`
	Head       string   `json:"head"`
	HeadBranch string   `json:"head_branch,omitempty"`
	Draft      bool     `json:"draft,omitempty"`
	Labels     []string `json:"labels,omitempty"`
	// From is FromSame, FromFork or FromUnknown; anything else counts as unknown.
	From       string     `json:"from"`
	Updated    time.Time  `json:"updated"`
	ReadySince *time.Time `json:"ready_since,omitempty"`
	// Title and Author, which a forge with CapLand tells, make the commit a train lands the change as.
	Title  string  `json:"title,omitempty"`
	Author *Person `json:"author,omitempty"`
}

// Person is a commit's author as git writes one.
type Person struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// CloseArgs close a change, by its id, with a comment.
type CloseArgs struct {
	Change  string `json:"change"`
	Comment string `json:"comment"`
}

type StatusArgs struct {
	Commit  string `json:"commit"`
	Context string `json:"context"`
	State   string `json:"state"`
	Text    string `json:"text,omitempty"`
	URL     string `json:"url,omitempty"`
}

// StatusesArgs ask for a commit's newest status per context.
type StatusesArgs struct {
	Commit string `json:"commit"`
}

type StatusesAnswer struct {
	Statuses []Status `json:"statuses"`
}

// Status is a commit's newest status in one context, its state in the core's names.
type Status struct {
	Context string     `json:"context"`
	State   string     `json:"state"`
	Text    string     `json:"text,omitempty"`
	URL     string     `json:"url,omitempty"`
	Updated *time.Time `json:"updated,omitempty"`
}

// CommentArgs keep one comment on a change: the one whose body holds Marker is updated, or made
// when there is none, and any other with the marker removed.
type CommentArgs struct {
	Change string `json:"change"`
	Marker string `json:"marker"`
	Body   string `json:"body"`
}

type SubjectArgs struct {
	Commit string `json:"commit"`
}

type SubjectAnswer struct {
	Subject string `json:"subject"`
}

// LinksArgs ask for web links; links sends no requests.
type LinksArgs struct {
	Commit string `json:"commit,omitempty"`
	File   string `json:"file,omitempty"`
	Change string `json:"change,omitempty"`
}

// WebLinks is the forge's links' answer: a page per thing asked about, empty where the host
// has none.
type WebLinks struct {
	Commit string `json:"commit,omitempty"`
	File   string `json:"file,omitempty"`
	Change string `json:"change,omitempty"`
}
