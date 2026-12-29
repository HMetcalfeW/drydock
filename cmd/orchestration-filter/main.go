// Command orchestration-filter hosts the private kagent ingress filter.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/HMetcalfeW/drydock/internal/orchestration"
)

const (
	listenAddr          = ":8080"
	controllerOrigin    = "http://kagent-controller.kagent.svc.cluster.local:8083"
	readinessDrainDelay = 10 * time.Second
	shutdownTimeout     = orchestration.RequestTimeout + 5*time.Second
)

var (
	serviceAccount         = "/var/run/secrets/kubernetes.io/serviceaccount/"
	newDefaultServerConfig = defaultServerConfig
)

type serverConfig struct {
	listenAddr      string
	readinessDelay  time.Duration
	shutdownTimeout time.Duration
	onListen        func(net.Addr)
	newTimer        func(time.Duration) (<-chan time.Time, func() bool)
	listen          func(context.Context, string) (net.Listener, error)
}

func defaultServerConfig() serverConfig {
	return serverConfig{
		listenAddr:      listenAddr,
		readinessDelay:  readinessDrainDelay,
		shutdownTimeout: shutdownTimeout,
	}
}

type readinessHandler struct {
	draining *atomic.Bool
	next     http.Handler
}

func (h *readinessHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.draining.Load() && r.Method == http.MethodGet &&
		r.URL.Path == "/readyz" && r.URL.RawPath == "" && r.URL.RawQuery == "" && !r.URL.ForceQuery {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "Service Unavailable\n")
		return
	}
	h.next.ServeHTTP(w, r)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runMain(ctx, os.Getenv, serviceAccount, newDefaultServerConfig(), slog.Default())
	stop()
	if code != 0 {
		os.Exit(code)
	}
}

func runMain(ctx context.Context, getenv func(string) string, mount string, cfg serverConfig, logger *slog.Logger) int {
	if logger == nil {
		logger = slog.Default()
	}
	handler, sweeper, cleanup, err := newFilter(getenv, mount, logger)
	if err != nil {
		logger.Error("orchestration filter configuration is invalid", "func", "runMain", "error", err)
		return 1
	}
	defer cleanup()
	// The sweep runs for as long as the server does and is waited for before the transports close.
	sweepCtx, stopSweep := context.WithCancel(ctx)
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		sweeper.Run(sweepCtx)
	}()
	defer func() {
		stopSweep()
		<-swept
	}()
	if err := runServer(ctx, handler, cfg, logger); err != nil {
		return 1
	}
	return 0
}

func runServer(ctx context.Context, handler http.Handler, cfg serverConfig, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	if ctx.Err() != nil {
		logger.Info("orchestration filter stopped", "func", "runServer")
		return nil
	}
	listen := cfg.listen
	if listen == nil {
		listen = func(ctx context.Context, addr string) (net.Listener, error) {
			return (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
		}
	}
	newTimer := cfg.newTimer
	if newTimer == nil {
		newTimer = func(d time.Duration) (<-chan time.Time, func() bool) {
			timer := time.NewTimer(d)
			return timer.C, timer.Stop
		}
	}

	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()

	var draining atomic.Bool
	server := &http.Server{
		Addr:              cfg.listenAddr,
		Handler:           &readinessHandler{draining: &draining, next: handler},
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      orchestration.RequestTimeout + 5*time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	defer func() { _ = server.Close() }()

	ln, err := listen(ctx, cfg.listenAddr)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			logger.Info("orchestration filter stopped", "func", "runServer")
			return nil
		}
		logger.Error("orchestration filter listener failed", "func", "runServer", "error", err)
		return err
	}
	if ctx.Err() != nil {
		_ = ln.Close()
		logger.Info("orchestration filter stopped", "func", "runServer")
		return nil
	}
	if cfg.onListen != nil {
		cfg.onListen(ln.Addr())
	}

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(ln)
	}()

	select {
	case err := <-serveErr:
		return unexpectedServeError(err, logger)
	case <-ctx.Done():
	}

	draining.Store(true)
	logger.Info("orchestration filter draining", "func", "runServer",
		"readinessDelay", cfg.readinessDelay, "shutdownTimeout", cfg.shutdownTimeout)
	serveDone := false
	var serveFailure error
	if cfg.readinessDelay > 0 {
		timerC, stopTimer := newTimer(cfg.readinessDelay)
		select {
		case err := <-serveErr:
			stopTimer()
			serveDone = true
			serveFailure = unexpectedServeError(err, logger)
		case <-timerC:
		}
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), cfg.shutdownTimeout)
	defer cancelShutdown()
	var errs []error
	if shutdownErr := server.Shutdown(shutdownCtx); shutdownErr != nil {
		logger.Error("orchestration filter graceful shutdown failed; forcing close",
			"func", "runServer", "error", shutdownErr)
		errs = append(errs, shutdownErr)
		if closeErr := server.Close(); closeErr != nil {
			logger.Error("orchestration filter forced close failed", "func", "runServer", "error", closeErr)
			errs = append(errs, closeErr)
		}
		cancelBase()
	}
	if !serveDone {
		serveFailure = unexpectedServeError(<-serveErr, logger)
	}
	if serveFailure != nil {
		errs = append(errs, serveFailure)
	}
	if len(errs) == 0 {
		logger.Info("orchestration filter stopped", "func", "runServer")
	}
	return errors.Join(errs...)
}

func unexpectedServeError(err error, logger *slog.Logger) error {
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	logger.Error("orchestration filter listener failed", "func", "runServer", "error", err)
	return err
}

// newFilter builds the handler and the sweeper of per-request Agents, which share one Agent client.
func newFilter(getenv func(string) string, mount string, logger *slog.Logger) (http.Handler, *orchestration.Sweeper, func(), error) {
	host, port := getenv("KUBERNETES_SERVICE_HOST"), getenv("KUBERNETES_SERVICE_PORT")
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if net.ParseIP(host) == nil || err != nil || portNumber == 0 {
		return nil, nil, nil, errors.New("missing or invalid Kubernetes service address")
	}
	publicPort := getenv("DRYDOCK_GATEWAY_PUBLIC_PORT")
	if publicPort == "" {
		publicPort = "443"
	}
	publicPortNumber, err := strconv.ParseUint(publicPort, 10, 16)
	if err != nil || publicPortNumber == 0 {
		return nil, nil, nil, errors.New("invalid orchestration public port")
	}
	caPEM, err := readMount(mount, "ca.crt", 1<<20)
	ca := x509.NewCertPool()
	if err != nil || !ca.AppendCertsFromPEM(caPEM) {
		return nil, nil, nil, errors.New("missing or invalid Kubernetes service CA")
	}
	credential := func() (string, error) {
		return mountedCredential(mount)
	}
	if _, err := credential(); err != nil {
		return nil, nil, nil, err
	}
	descriptions, err := agentDescriptions(getenv("DRYDOCK_AGENT_DESCRIPTIONS"))
	if err != nil {
		return nil, nil, nil, err
	}
	definitions, err := agentDefinitions(getenv("DRYDOCK_AGENT_DEFINITIONS"))
	if err != nil {
		return nil, nil, nil, err
	}
	workspace, err := workspaceAgents(getenv("DRYDOCK_WORKSPACE_AGENTS"))
	if err != nil {
		return nil, nil, nil, err
	}
	build, err := buildAgents(getenv("DRYDOCK_BUILD_AGENTS"), workspace)
	if err != nil {
		return nil, nil, nil, err
	}
	maxRepository, err := wholeNumber(getenv, "DRYDOCK_MAX_REPOSITORY_MIB")
	if err != nil {
		return nil, nil, nil, err
	}
	limits, err := limitsFromEnv(getenv)
	if err != nil {
		return nil, nil, nil, err
	}
	efforts, err := agentEfforts(getenv("DRYDOCK_AGENT_EFFORTS"))
	if err != nil {
		return nil, nil, nil, err
	}
	private, err := privateRepositories(getenv("DRYDOCK_PRIVATE_REPOSITORIES"))
	if err != nil {
		return nil, nil, nil, err
	}
	reviewTransport := newTransport()
	reviewTransport.TLSClientConfig = &tls.Config{RootCAs: ca, MinVersion: tls.VersionTLS12}
	review := orchestration.TokenReviewer(&http.Client{Transport: reviewTransport, Timeout: 5 * time.Second},
		"https://"+net.JoinHostPort(host, port), credential)
	// The same API-server transport serves the per-request Agent client, with a bound of its own.
	runs, err := orchestration.NewAgentAPI(&http.Client{Transport: reviewTransport, Timeout: 5 * time.Second},
		"https://"+net.JoinHostPort(host, port), credential)
	if err != nil {
		reviewTransport.CloseIdleConnections()
		return nil, nil, nil, err
	}
	upstreamTransport := newTransport()
	handler, err := orchestration.New(orchestration.Config{
		Hostname:   getenv("DRYDOCK_GATEWAY_HOSTNAME"),
		PublicPort: int(publicPortNumber),
		Audience:   getenv("DRYDOCK_TOKEN_AUDIENCE"),
		Subjects:   strings.Split(getenv("DRYDOCK_ALLOWED_SUBJECTS"), ","),
		Agents:     strings.Split(getenv("DRYDOCK_ALLOWED_AGENTS"), ","),

		DecisionsModel: getenv("DRYDOCK_DECISIONS_MODEL"),
		DecisionsURL:   getenv("DRYDOCK_DECISIONS_URL"),

		AgentDescriptions:   descriptions,
		Definitions:         definitions,
		WorkspaceAgents:     workspace,
		BuildAgents:         build,
		Efforts:             efforts,
		Runs:                runs,
		MaxRepositoryMiB:    maxRepository,
		PrivateRepositories: private,
		SnapshotStore:       getenv("DRYDOCK_SNAPSHOT_STORE"),
		Limits:              limits,
		Logger:              logger,
	}, review, controllerOrigin, &http.Client{Transport: upstreamTransport, Timeout: orchestration.RequestTimeout})
	if err != nil {
		reviewTransport.CloseIdleConnections()
		upstreamTransport.CloseIdleConnections()
		return nil, nil, nil, err
	}
	cleanup := func() {
		reviewTransport.CloseIdleConnections()
		upstreamTransport.CloseIdleConnections()
		// The handler owns the decisions client's transport, which no caller holds.
		if closer, ok := handler.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
	return handler, orchestration.NewSweeper(runs, limits, logger), cleanup, nil
}

// agentDescriptions parses the optional JSON object of agent name -> description; unset means none.
func agentDescriptions(raw string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	var descriptions map[string]string
	if err := json.Unmarshal([]byte(raw), &descriptions); err != nil {
		return nil, errors.New("DRYDOCK_AGENT_DESCRIPTIONS is not a JSON object of strings")
	}
	return descriptions, nil
}

var (
	definitionModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	providerTypes   = []string{"mock", "anthropic", "bedrock", "openrouter", "selfhosted"}
)

// agentDefinitions parses the optional JSON object of agent name -> {"model", "provider"} for the allowed
// agents that the release declares. Unset or empty means none; anything else that is not exactly
// that shape (a duplicate or unknown key, an empty or malformed value, an unknown provider type) is refused,
// so a bad value stops the filter instead of widening or silently dropping what it serves.
func agentDefinitions(raw string) (map[string]orchestration.Definition, error) {
	if raw == "" {
		return nil, nil
	}
	var definitions map[string]orchestration.Definition
	if err := jsonv2.Unmarshal([]byte(raw), &definitions, jsonv2.RejectUnknownMembers(true)); err != nil || definitions == nil {
		return nil, errors.New("DRYDOCK_AGENT_DEFINITIONS is not a JSON object of agent definitions")
	}
	for name, d := range definitions {
		if name == "" || !definitionModel.MatchString(d.Model) || !slices.Contains(providerTypes, d.Provider) {
			return nil, errors.New("DRYDOCK_AGENT_DEFINITIONS holds an invalid agent definition")
		}
	}
	return definitions, nil
}

// workspaceAgents parses the optional JSON list of the agents that take a workspace. orchestration.New checks
// that each has a definition.
func workspaceAgents(raw string) ([]string, error) {
	return agentNames("DRYDOCK_WORKSPACE_AGENTS", raw)
}

// buildAgents parses the optional JSON list of the build agents, each of which must take a workspace.
func buildAgents(raw string, workspace []string) ([]string, error) {
	names, err := agentNames("DRYDOCK_BUILD_AGENTS", raw)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if !slices.Contains(workspace, name) {
			return nil, errors.New("DRYDOCK_BUILD_AGENTS names an agent that takes no workspace")
		}
	}
	return names, nil
}

// agentNames parses the optional JSON list of agent names in variable. Unset or empty means none; anything
// but a list of distinct names is refused.
func agentNames(variable, raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	var names []string
	if err := jsonv2.Unmarshal([]byte(raw), &names); err != nil || names == nil {
		return nil, errors.New(variable + " is not a JSON list of agent names")
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if name == "" || seen[name] {
			return nil, errors.New(variable + " holds an empty or repeated name")
		}
		seen[name] = true
	}
	return names, nil
}

// agentEfforts parses the optional JSON object of agent name -> {"default", "allowed"} that names the levels a
// caller may choose for an agent's repository run. Unset or empty means none; anything else that is not that
// shape is refused. orchestration.New checks the names and the levels. It is not part of
// DRYDOCK_AGENT_DEFINITIONS because a filter from before it refuses unknown members there.
func agentEfforts(raw string) (map[string]orchestration.AgentEfforts, error) {
	if raw == "" {
		return nil, nil
	}
	var efforts map[string]orchestration.AgentEfforts
	if err := jsonv2.Unmarshal([]byte(raw), &efforts, jsonv2.RejectUnknownMembers(true)); err != nil || efforts == nil {
		return nil, errors.New("DRYDOCK_AGENT_EFFORTS is not a JSON object of agent effort levels")
	}
	return efforts, nil
}

// privateRepositories parses the optional JSON object of repository URL -> Secret name. Unset or empty means
// none; anything else that is not that shape, a repeated URL included, is refused. orchestration.New checks
// the URLs, the names and how many there are. No error carries a part of the value.
func privateRepositories(raw string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	var repositories map[string]string
	if err := jsonv2.Unmarshal([]byte(raw), &repositories); err != nil || repositories == nil {
		return nil, errors.New("DRYDOCK_PRIVATE_REPOSITORIES is not a JSON object of repository URLs and Secret names")
	}
	return repositories, nil
}

func mountedCredential(mount string) (string, error) {
	data, err := readMount(mount, "token", 8192)
	token := strings.TrimSpace(string(data))
	if err != nil || token == "" {
		return "", errors.New("missing or invalid TokenReview credential")
	}
	return token, nil
}

func readMount(mount, name string, maxBytes int64) ([]byte, error) {
	root, err := os.OpenRoot(mount)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, errors.New("mounted file exceeds its limit")
	}
	return data, err
}

func newTransport() *http.Transport {
	return &http.Transport{
		DialContext:            (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:           64,
		MaxIdleConnsPerHost:    32,
		IdleConnTimeout:        30 * time.Second,
		TLSHandshakeTimeout:    5 * time.Second,
		MaxResponseHeaderBytes: 32 << 10,
		DisableCompression:     true,
	}
}

// wholeNumber reads a variable that holds a whole number. A missing one is 0, which takes the filter's
// default; New checks the range.
func wholeNumber(getenv func(string) string, name string) (int, error) {
	raw := getenv(name)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s is not a whole number from 1", name)
	}
	return n, nil
}

// limitsFromEnv reads the variables the chart renders for the limits under orchestration.
func limitsFromEnv(getenv func(string) string) (orchestration.Limits, error) {
	var limits orchestration.Limits
	for _, v := range []struct {
		name string
		into *int
	}{
		{"DRYDOCK_MAX_RUNS", &limits.MaxRuns},
		{"DRYDOCK_SNAPSHOT_UPLOAD_MINUTES", &limits.SnapshotUploadMinutes},
		{"DRYDOCK_RUN_START_MINUTES", &limits.RunStartMinutes},
		{"DRYDOCK_RUN_MAX_AGE_HOURS", &limits.RunMaxAgeHours},
		{"DRYDOCK_RESULT_PAGE_KIB", &limits.ResultPageKiB},
		{"DRYDOCK_LIST_RUNS", &limits.ListRuns},
		{"DRYDOCK_MAX_CALLS", &limits.MaxCalls},
	} {
		n, err := wholeNumber(getenv, v.name)
		if err != nil {
			return orchestration.Limits{}, err
		}
		*v.into = n
	}
	if raw := getenv("DRYDOCK_ROUTING_CONFIDENCE"); raw != "" {
		confidence, err := strconv.ParseFloat(raw, 64)
		// Written so that NaN fails; 0 would take the default.
		if err != nil || !(confidence > 0) {
			return orchestration.Limits{}, errors.New("DRYDOCK_ROUTING_CONFIDENCE is not a number above 0")
		}
		limits.RoutingConfidence = confidence
	}
	return limits, nil
}
