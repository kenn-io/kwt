package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

const (
	defaultFleetClientTimeout = 2 * time.Second
	// manifestBuildTimeout is longer than a send because the build runs Git in
	// every project and worktree.
	manifestBuildTimeout = 5 * time.Second
)

// ClientOptions configures a fleet hub HTTP client.
type ClientOptions struct {
	HubURL  string
	Token   string
	Timeout time.Duration
}

// Client publishes manifests to and reads state from a fleet hub.
type Client struct {
	hubURL     string
	token      string
	httpClient *http.Client
}

// ManifestBuildProvider builds the local manifest used by best-effort publish.
type ManifestBuildProvider interface {
	Build(context.Context, *models.Config) (*Manifest, error)
}

// LoadToken loads the sync bearer token from the configured source.
func LoadToken(cfg models.FleetConfig) (string, error) {
	if tokenFile := strings.TrimSpace(cfg.TokenFile); tokenFile != "" {
		body, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", fmt.Errorf("read sync token file: %w", err)
		}
		return nonEmptyToken(string(body), "sync token file")
	}

	if tokenEnv := strings.TrimSpace(cfg.TokenEnv); tokenEnv != "" {
		value, ok := os.LookupEnv(tokenEnv)
		if !ok {
			return "", fmt.Errorf("sync token environment variable %q is not set", tokenEnv)
		}
		return nonEmptyToken(value, "sync token environment variable "+tokenEnv)
	}

	return "", errors.New("sync token is not configured")
}

// EffectiveHubURL returns the configured hub URL, falling back to the local hub listener.
func EffectiveHubURL(cfg models.FleetConfig) string {
	if hubURL := strings.TrimSpace(cfg.HubURL); hubURL != "" {
		return hubURL
	}
	if listenAddr := strings.TrimSpace(cfg.Hub.ListenAddr); listenAddr != "" {
		if strings.HasPrefix(listenAddr, "http://") || strings.HasPrefix(listenAddr, "https://") {
			return strings.TrimRight(listenAddr, "/")
		}
		return "http://" + listenAddr
	}
	return ""
}

// NewClient creates a fleet hub client.
func NewClient(opts ClientOptions) *Client {
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = defaultFleetClientTimeout
	}
	hubURL := strings.TrimRight(strings.TrimSpace(opts.HubURL), "/")
	client := &Client{hubURL: hubURL, token: strings.TrimSpace(opts.Token)}
	client.httpClient = &http.Client{
		Timeout:   timeout,
		Transport: fleetTransport(),
		// The proof covers only the server that hub_url names.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("the sync hub answers with a redirect; set fleet.hub_url to its final address")
		},
	}
	return client
}

func fleetTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		if req != nil && req.URL != nil && req.URL.Scheme == "http" &&
			isLoopbackHost(req.URL.Hostname()) {
			return nil, nil
		}
		return http.ProxyFromEnvironment(req)
	}
	return transport
}

// Publish sends one manifest to the fleet hub.
func (c *Client) Publish(ctx context.Context, manifest Manifest) error {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(manifest); err != nil {
		return fmt.Errorf("encode sync manifest: %w", err)
	}

	if err := c.proveHub(ctx); err != nil {
		return err
	}
	req, err := c.newRequest(
		ctx,
		http.MethodPost,
		"/api/v1/fleet/hosts/"+url.PathEscape(manifest.HostID)+"/manifest",
		&body,
	)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("publish sync manifest: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if !successStatus(resp.StatusCode) {
		return responseError("publish sync manifest", resp)
	}
	return nil
}

// State reads the current fleet state from the hub.
func (c *Client) State(ctx context.Context, etag string) (FleetState, string, bool, error) {
	if err := c.proveHub(ctx); err != nil {
		return FleetState{}, "", false, err
	}
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/fleet/state", nil)
	if err != nil {
		return FleetState{}, "", false, err
	}
	if etag = strings.TrimSpace(etag); etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return FleetState{}, "", false, fmt.Errorf("read sync state: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	responseETag := resp.Header.Get("ETag")
	if resp.StatusCode == http.StatusNotModified {
		return FleetState{}, responseETag, true, nil
	}
	if !successStatus(resp.StatusCode) {
		return FleetState{}, responseETag, false, responseError("read sync state", resp)
	}

	var state FleetState
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		return FleetState{}, responseETag, false, fmt.Errorf("decode sync state: %w", err)
	}
	return state, responseETag, false, nil
}

// Forget removes one host from the fleet hub state.
func (c *Client) Forget(ctx context.Context, hostID string) error {
	if err := c.proveHub(ctx); err != nil {
		return err
	}
	req, err := c.newRequest(ctx, http.MethodDelete, "/api/v1/fleet/hosts/"+url.PathEscape(hostID), nil)
	if err != nil {
		return err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("forget sync host: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if !successStatus(resp.StatusCode) {
		return responseError("forget sync host", resp)
	}
	return nil
}

// PublishBestEffort attempts to publish local sync state without failing callers.
func PublishBestEffort(ctx context.Context, cfg *models.Config, builder ManifestBuildProvider, warn io.Writer) error {
	if cfg == nil || !cfg.Fleet.Enabled {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	ctx, cancel := context.WithTimeout(ctx, manifestBuildTimeout+defaultFleetClientTimeout)
	defer cancel()

	result := make(chan error, 1)
	go func() {
		result <- publishBestEffort(ctx, cfg, builder)
	}()

	var err error
	select {
	case err = <-result:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		writeFleetWarning(warn, err)
	}
	return nil
}

func publishBestEffort(ctx context.Context, cfg *models.Config, builder ManifestBuildProvider) error {
	hubURL := EffectiveHubURL(cfg.Fleet)
	if hubURL == "" {
		return errors.New("sync hub URL is not configured")
	}
	// Fail before the manifest build: it spawns git subprocesses across every
	// project and worktree, which is wasted work when the hub is unusable.
	if err := validateBearerHubURL(hubURL); err != nil {
		return err
	}
	token, err := LoadToken(cfg.Fleet)
	if err != nil {
		return err
	}
	if builder == nil {
		return errors.New("sync manifest builder is not configured")
	}
	buildCtx, cancel := context.WithTimeout(ctx, manifestBuildTimeout)
	defer cancel()
	manifest, err := builder.Build(buildCtx, cfg)
	if err != nil {
		return err
	}
	if manifest == nil {
		return errors.New("sync manifest builder returned nil manifest")
	}
	return NewClient(ClientOptions{
		HubURL:  hubURL,
		Token:   token,
		Timeout: defaultFleetClientTimeout,
	}).Publish(ctx, *manifest)
}

// newRequest returns a request with the token, for a hub that proved itself.
func (c *Client) newRequest(ctx context.Context, method string, path string, body io.Reader) (*http.Request, error) {
	req, err := c.newRequestWithoutToken(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return req, nil
}

func (c *Client) newRequestWithoutToken(ctx context.Context, method string, path string, body io.Reader) (*http.Request, error) {
	if c == nil {
		return nil, errors.New("sync client is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if c.hubURL == "" {
		return nil, errors.New("sync hub URL is not configured")
	}
	if err := validateBearerHubURL(c.hubURL); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, method, c.hubURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("create sync request: %w", err)
	}
	return req, nil
}

// ValidateHubURL reports whether a hub URL is usable for bearer-token
// requests, so callers can fail fast instead of at the first request.
func ValidateHubURL(raw string) error {
	return validateBearerHubURL(raw)
}

func validateBearerHubURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse sync hub URL: %w", err)
	}
	if parsed.Scheme != "http" {
		return nil
	}
	host := parsed.Hostname()
	if isLoopbackHost(host) {
		return nil
	}
	return fmt.Errorf("plaintext sync hub URL %q is only allowed for loopback; use HTTPS for multi-machine hubs", raw)
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func nonEmptyToken(raw string, source string) (string, error) {
	token := strings.TrimSpace(raw)
	if token == "" {
		return "", fmt.Errorf("%s is empty", source)
	}
	return token, nil
}

func successStatus(status int) bool {
	return status >= http.StatusOK && status <= 299
}

func responseError(action string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	message := strings.TrimSpace(string(body))
	if message == "" {
		return fmt.Errorf("%s: hub returned %s", action, resp.Status)
	}
	return fmt.Errorf("%s: hub returned %s: %s", action, resp.Status, message)
}

func writeFleetWarning(warn io.Writer, err error) {
	if warn == nil || err == nil {
		return
	}
	_, _ = fmt.Fprintf(warn, "warning: sync publish failed: %s\n", utils.PrintableText(err.Error()))
}
