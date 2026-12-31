// Package orchestration implements the private, authenticated kagent ingress.
package orchestration

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	agentNamespace  = "kagent"
	agentPathPrefix = "/agents/" + agentNamespace + "/"
	cardSuffix      = "/.well-known/agent-card.json"
	maxRequestBytes = 256 << 10
	maxReplyBytes   = 8 << 20
	// maxDefinitions bounds how many agents may have a definition, and so take a workspace.
	maxDefinitions = 31
	// RequestTimeout bounds authentication and upstream work together.
	RequestTimeout = 90 * time.Second
	// callsAtLimit is what a caller reads when no slot is free. It takes the number of slots.
	callsAtLimit = "drydock is serving its limit of %d calls at once (orchestration.maxCalls). This call was not started: " +
		"nothing was created, sent to an agent or billed. Send the same call again, with the same message_id if it has one."
)

var (
	dnsLabel   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	errTooBig  = errors.New("body exceeds the configured limit")
	errBackend = errors.New("orchestration backend unavailable")

	// effortLevel is the shape of a reasoning effort level. The chart holds the list of levels; the filter
	// only needs one to be a plain word.
	effortLevel = regexp.MustCompile(`^[a-z]+$`)
)

// Config binds the edge to one public HTTPS origin and a closed agent and identity allowlist.
type Config struct {
	Hostname   string
	PublicPort int
	Audience   string
	Subjects   []string
	Agents     []string
	// DecisionsModel and DecisionsURL enable the advisory suggest_agent tool; both or neither.
	DecisionsModel string
	DecisionsURL   string
	// AgentDescriptions optionally maps an allowed agent to a one-line description that suggest_agent
	// shows the decision model.
	AgentDescriptions map[string]string
	// Definitions says where the requests of the allowed agents that the release declares go.
	// WorkspaceAgents names those of them that take a workspace; with none named, no agent does. Runs is
	// the client that creates their per-request Agents; with none, no request takes a workspace.
	Definitions     map[string]Definition
	WorkspaceAgents []string
	Runs            *AgentAPI
	// BuildAgents names the workspace agents that build. Their per-request Agents are on the build Harness,
	// they take one public github.com repository and no effort. The caller checks that each is in
	// WorkspaceAgents.
	BuildAgents []string
	// MaxRepositoryMiB is the largest repository that a per-request Agent may check out; 0 is 250.
	MaxRepositoryMiB int
	// PrivateRepositories maps the https://github.com/<owner>/<repo> URL of a private repository to the name of
	// the Secret in the agents' namespace that holds its credential. The filter never reads the Secret, and
	// sends GitHub nothing about a listed URL.
	PrivateRepositories map[string]string
	// SnapshotStore is the http origin of the store of folder snapshots. With none the filter has no
	// /snapshots path and takes no snapshot workspace.
	SnapshotStore string
	// Limits are the other numbers an operator may change.
	Limits Limits
	// Efforts names the agents of Definitions whose effort a caller may choose for a repository run. The levels
	// of one that WorkspaceAgents does not name, or that BuildAgents does, are ignored.
	Efforts map[string]AgentEfforts
	// Logger takes one line per failed controller or Kubernetes API call; nil is slog.Default.
	Logger *slog.Logger
}

type endpointKey struct {
	method string
	path   string
}

type filter struct {
	publicOrigin         string
	subjects             map[string]bool
	agents               map[string]bool
	endpoints            map[endpointKey]url.URL
	review               ReviewFunc
	origin               url.URL
	client               *http.Client
	decisions            *decisions
	descriptions         map[string]string
	definitions          map[string]Definition
	workspaceAgents      map[string]bool
	buildAgents          map[string]bool
	efforts              map[string]AgentEfforts
	runs                 *runs
	snapshots            *snapshotStore
	routingConfidence    float64
	resultPageBytes      int
	listRuns             int
	mcp                  http.Handler
	calls                chan struct{} // one element for each call being served
	logger               *slog.Logger
	now                  func() time.Time
	findMaxSessionPages  int
	findMaxSessions      int
	findMaxTaskPages     int
	findMaxTimelinePages int
	runsReadBudget       time.Duration
}

// New creates a handler that only dispatches reviewed A2A and MCP operations.
func New(cfg Config, review ReviewFunc, controllerOrigin string, client *http.Client) (http.Handler, error) {
	if cfg.Audience != Audience || len(cfg.Subjects) == 0 || len(cfg.Agents) == 0 {
		return nil, errors.New("the kagent audience, subjects and agents are required")
	}
	publicOrigin, err := gatewayOrigin(cfg.Hostname, cfg.PublicPort)
	if err != nil {
		return nil, err
	}
	if err := cfg.Limits.check(); err != nil {
		return nil, err
	}
	limits := cfg.Limits.withDefaults()
	decide, err := newDecisions(cfg.DecisionsModel, cfg.DecisionsURL)
	if err != nil {
		return nil, err
	}
	origin, ok := bareOrigin(controllerOrigin)
	if review == nil || client == nil || !ok {
		return nil, errBackend
	}
	h := &filter{
		publicOrigin:         publicOrigin,
		subjects:             make(map[string]bool),
		agents:               make(map[string]bool),
		endpoints:            make(map[endpointKey]url.URL, len(cfg.Agents)*2),
		review:               review,
		origin:               *origin,
		client:               directClient(client),
		decisions:            decide,
		routingConfidence:    limits.RoutingConfidence,
		resultPageBytes:      limits.ResultPageKiB << 10,
		listRuns:             limits.ListRuns,
		logger:               cfg.Logger,
		now:                  time.Now,
		findMaxSessionPages:  defaultFindMaxSessionPages,
		findMaxSessions:      defaultFindMaxSessions,
		findMaxTaskPages:     defaultFindMaxTaskPages,
		findMaxTimelinePages: defaultFindMaxTimelinePages,
		runsReadBudget:       defaultRunsReadBudget,
		calls:                make(chan struct{}, limits.MaxCalls),
	}
	for _, subject := range cfg.Subjects {
		account, ok := strings.CutPrefix(subject, "system:serviceaccount:")
		namespace, name, split := strings.Cut(account, ":")
		if !ok || !split || len(namespace) > 63 || !dnsLabel.MatchString(namespace) || !validDNSName(name) {
			return nil, errors.New("an allowed subject is not a Kubernetes ServiceAccount")
		}
		h.subjects[subject] = true
	}
	for _, agent := range cfg.Agents {
		if !validDNSName(agent) {
			return nil, errors.New("an allowed agent is not a Kubernetes DNS name")
		}
		h.agents[agent] = true
		u := *origin
		u.Path = agentPathPrefix + agent
		h.endpoints[endpointKey{method: http.MethodPost, path: u.Path}] = u
		u.Path = agentPathPrefix + agent + cardSuffix
		h.endpoints[endpointKey{method: http.MethodGet, path: u.Path}] = u
	}
	if h.descriptions, err = checkDescriptions(cfg.AgentDescriptions, h.agents); err != nil {
		return nil, err
	}
	if err := h.setRuns(cfg); err != nil {
		return nil, err
	}
	maxMiB := cmp.Or(cfg.MaxRepositoryMiB, defaultMaxRepositoryMiB)
	if h.snapshots, err = newSnapshotStore(cfg.SnapshotStore, limits, maxMiB); err != nil {
		return nil, err
	}
	if h.runs != nil {
		h.runs.snapshots = h.snapshots
	}
	h.mcp = h.mcpHandler()
	return h, nil
}

// setRuns takes the definitions, each of which must be an allowed agent, and the workspace agents, each of
// which must have a definition, and builds the per-request Agent support when there is a client for it.
func (h *filter) setRuns(cfg Config) error {
	if cfg.MaxRepositoryMiB < 0 || cfg.MaxRepositoryMiB > maxRepositoryMiBCeiling {
		return fmt.Errorf("the repository size limit must be from 1 to %d MiB", maxRepositoryMiBCeiling)
	}
	if err := checkPrivateRepositories(cfg.PrivateRepositories); err != nil {
		return err
	}
	if len(cfg.Definitions) > maxDefinitions {
		return errors.New("too many agent definitions")
	}
	for name := range h.agents {
		if strings.HasPrefix(name, runNamePrefix) {
			return errors.New("an allowed agent is named like a per-request agent")
		}
	}
	for name, d := range cfg.Definitions {
		if !h.agents[name] {
			return fmt.Errorf("an agent definition names %q, which is not an allowed agent", name)
		}
		if d.Model == "" || d.Provider == "" {
			return fmt.Errorf("the agent definition %q needs a model and a provider", name)
		}
	}
	h.definitions = maps.Clone(cfg.Definitions)
	h.workspaceAgents = map[string]bool{}
	for _, name := range cfg.WorkspaceAgents {
		if _, ok := h.definitions[name]; !ok {
			return fmt.Errorf("a workspace agent names %q, which has no agent definition", name)
		}
		h.workspaceAgents[name] = true
	}
	h.buildAgents = map[string]bool{}
	for _, name := range cfg.BuildAgents {
		h.buildAgents[name] = true
	}
	h.efforts = map[string]AgentEfforts{}
	for name, levels := range cfg.Efforts {
		if _, ok := cfg.Definitions[name]; !ok {
			return fmt.Errorf("effort levels name %q, which has no agent definition", name)
		}
		if !validEfforts(name, levels) {
			return fmt.Errorf("the effort levels of %q are not valid", name)
		}
		// A chart older than this filter can name levels for an agent that takes no workspace. They are not
		// offered, and the filter still starts. A build agent takes none: a level's template is not a build
		// definition.
		if h.workspaceAgents[name] && !h.buildAgents[name] {
			h.efforts[name] = levels
		}
	}
	if cfg.Runs != nil {
		h.runs = newRuns(cfg.Runs)
		h.runs.logger = cfg.Logger
		h.runs.private = maps.Clone(cfg.PrivateRepositories)
		h.runs.build = h.buildAgents
		h.runs.readyDeadline = cfg.Limits.startDeadline()
		if cfg.MaxRepositoryMiB != 0 {
			h.runs.maxMiB = cfg.MaxRepositoryMiB
		}
	}
	return nil
}

// validEfforts holds each level to a plain word, so that "<name>.<level>" is one template name of at most 63
// characters, and keeps the default out of the list: a run at the default is the agent's own template.
func validEfforts(name string, levels AgentEfforts) bool {
	if len(levels.Allowed) == 0 || levels.Default != "" && !effortLevel.MatchString(levels.Default) {
		return false
	}
	for i, level := range levels.Allowed {
		if !effortLevel.MatchString(level) || level == levels.Default || slices.Contains(levels.Allowed[:i], level) ||
			len(name)+1+len(level) > 63 {
			return false
		}
	}
	return true
}

func (h *filter) currentTime() time.Time {
	if h.now != nil {
		return h.now().UTC()
	}
	return time.Now().UTC()
}

// bareOrigin parses an http origin with nothing after its host.
func bareOrigin(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" {
		return nil, false
	}
	u.Host = strings.TrimSuffix(u.Host, ":")
	return u, true
}

func directClient(client *http.Client) *http.Client {
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &http.Client{
		Transport: transport,
		Timeout:   client.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func validDNSName(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) > 63 || !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func gatewayOrigin(host string, port int) (string, error) {
	dot := strings.LastIndexByte(host, '.')
	if host != "localhost" && (!validDNSName(host) || dot < 0 || host[dot+1] < 'a' || host[dot+1] > 'z') {
		return "", errors.New("invalid orchestration public hostname")
	}
	if port < 1 || port > 65535 {
		return "", errors.New("invalid orchestration public port")
	}
	if port != 443 {
		host = net.JoinHostPort(host, strconv.Itoa(port))
	}
	return "https://" + host, nil
}

func (h *filter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/readyz" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	upload := h.snapshots != nil && r.URL.Path == snapshotsPath
	timeout := RequestTimeout
	if upload {
		timeout = h.snapshots.uploadLimit
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	r = r.WithContext(ctx)
	token, identity, status := h.authenticate(r)
	// An upload lasts minutes and is streamed, so it leaves here, ahead of what bounds the calls whose body
	// is held in memory, and has a cap of its own.
	if upload && status == http.StatusOK {
		h.serveUpload(w, r, identity)
		return
	}
	if status != http.StatusOK {
		if r.URL.Path == "/mcp" && status == http.StatusServiceUnavailable && r.Context().Err() != nil {
			writeMCPContextError(w, r.Context().Err())
			return
		}
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		writeStatus(w, status)
		return
	}
	// The slot is held until the reply is written. There is no queue: a waiting call would hold memory too.
	select {
	case h.calls <- struct{}{}:
		defer func() { <-h.calls }()
	default:
		h.refuseCall(w, r)
		return
	}
	if r.URL.Path == "/mcp" {
		h.serveMCP(w, r, token, identity)
		return
	}
	h.serveA2A(w, r, token)
}

// refuseCall answers a call that got no slot. It reads the body away first: a caller that is still writing
// when the reply arrives can lose the reply to a broken pipe.
func (h *filter) refuseCall(w http.ResponseWriter, r *http.Request) {
	h.logFailure(r.Context(), "ServeHTTP", "admit", classCallsAtLimit, http.StatusTooManyRequests)
	_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxRequestBytes))
	http.Error(w, fmt.Sprintf(callsAtLimit, cap(h.calls)), http.StatusTooManyRequests)
}

func readRequest(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.ContentLength > maxRequestBytes {
		writeStatus(w, http.StatusRequestEntityTooLarge)
		return nil, false
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" || len(r.Header.Values("Content-Type")) != 1 ||
		len(r.Header.Values("Content-Encoding")) != 0 {
		writeStatus(w, http.StatusUnsupportedMediaType)
		return nil, false
	}
	body, err := readBounded(r.Body, maxRequestBytes)
	if errors.Is(err, errTooBig) {
		writeStatus(w, http.StatusRequestEntityTooLarge)
		return nil, false
	}
	if err != nil {
		if r.URL.Path == "/mcp" && r.Context().Err() != nil {
			writeMCPContextError(w, r.Context().Err())
			return nil, false
		}
		writeStatus(w, http.StatusBadRequest)
		return nil, false
	}
	return body, true
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(data)) > limit {
		return nil, errTooBig
	}
	return data, err
}

func writeStatus(w http.ResponseWriter, code int) {
	http.Error(w, http.StatusText(code), code)
}

func writeJSON(w http.ResponseWriter, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		writeStatus(w, http.StatusBadGateway)
		return
	}
	writeJSONBytes(w, data)
}

func writeJSONBytes(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}
