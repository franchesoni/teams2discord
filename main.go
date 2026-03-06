package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	graphV1             = "https://graph.microsoft.com/v1.0"
	graphBeta           = "https://graph.microsoft.com/beta"
	subscriptionTTL     = 55 * time.Minute
	renewBefore         = 15 * time.Minute
	discordMessageLimit = 1900
)

var breakTagPattern = regexp.MustCompile(`(?i)<\s*br\s*/?\s*>`)
var htmlTagPattern = regexp.MustCompile(`<[^>]+>`)

type config struct {
	graphTenantID         string
	graphClientID         string
	graphClientSecret     string
	graphUserID           string
	discordWebhookURL     string
	publicBaseURL         string
	subscriptionSecret    string
	enableChannelMessages bool
	graphAPIRoot          string
	addr                  string
}

func mustEnv(name string) string {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		log.Fatalf("missing required environment variable: %s", name)
	}
	return value
}

func envBool(name string, fallback bool) bool {
	value, ok := os.LookupEnv(name)
	if !ok {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func loadConfig() config {
	graphRoot := strings.TrimRight(strings.TrimSpace(os.Getenv("GRAPH_API_ROOT")), "/")
	if graphRoot == "" {
		graphRoot = "https://graph.microsoft.com"
	}
	addr := strings.TrimSpace(os.Getenv("ADDR"))
	if addr == "" {
		addr = ":8000"
	}

	return config{
		graphTenantID:         mustEnv("GRAPH_TENANT_ID"),
		graphClientID:         mustEnv("GRAPH_CLIENT_ID"),
		graphClientSecret:     mustEnv("GRAPH_CLIENT_SECRET"),
		graphUserID:           mustEnv("GRAPH_USER_ID"),
		discordWebhookURL:     mustEnv("DISCORD_WEBHOOK_URL"),
		publicBaseURL:         strings.TrimRight(mustEnv("PUBLIC_BASE_URL"), "/"),
		subscriptionSecret:    mustEnv("SUBSCRIPTION_SECRET"),
		enableChannelMessages: envBool("ENABLE_CHANNEL_MESSAGES", false),
		graphAPIRoot:          graphRoot,
		addr:                  addr,
	}
}

type subscriptionRecord struct {
	Name                string
	Resource            string
	SubscriptionAPIRoot string
	SubscriptionID      string
	ExpirationUTC       time.Time
}

func (r subscriptionRecord) toMap() map[string]any {
	var expiration any
	if !r.ExpirationUTC.IsZero() {
		expiration = r.ExpirationUTC.Format(time.RFC3339)
	}
	return map[string]any{
		"name":            r.Name,
		"subscription_id": r.SubscriptionID,
		"expiration_utc":  expiration,
		"resource":        r.Resource,
	}
}

type graphClient struct {
	httpClient   *http.Client
	tenantID     string
	clientID     string
	clientSecret string
	tokenMu      sync.Mutex
	accessToken  string
	tokenExpiry  time.Time
	graphAPIRoot string
}

func newGraphClient(cfg config) *graphClient {
	return &graphClient{
		httpClient:   &http.Client{Timeout: 30 * time.Second},
		tenantID:     cfg.graphTenantID,
		clientID:     cfg.graphClientID,
		clientSecret: cfg.graphClientSecret,
		graphAPIRoot: cfg.graphAPIRoot,
	}
}

func (c *graphClient) token(ctx context.Context) (string, error) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()

	if c.accessToken != "" && time.Until(c.tokenExpiry) > 2*time.Minute {
		return c.accessToken, nil
	}

	form := url.Values{}
	form.Set("client_id", c.clientID)
	form.Set("client_secret", c.clientSecret)
	form.Set("scope", c.graphAPIRoot+"/.default")
	form.Set("grant_type", "client_credentials")

	tokenURL := fmt.Sprintf("https://login.microsoftonline.com/%s/oauth2/v2.0/token", c.tenantID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("graph token request failed: %s", strings.TrimSpace(string(body)))
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", err
	}
	if tokenResp.AccessToken == "" {
		return "", errors.New("graph token response missing access_token")
	}

	c.accessToken = tokenResp.AccessToken
	c.tokenExpiry = time.Now().UTC().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
	return c.accessToken, nil
}

func (c *graphClient) request(ctx context.Context, method, endpoint string, payload any) (map[string]any, error) {
	token, err := c.token(ctx)
	if err != nil {
		return nil, err
	}

	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("graph %s %s failed: %d %s", method, endpoint, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if len(raw) == 0 {
		return map[string]any{}, nil
	}

	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return result, nil
}

type discordClient struct {
	httpClient *http.Client
	webhookURL string
}

func newDiscordClient(cfg config) *discordClient {
	return &discordClient{
		httpClient: &http.Client{Timeout: 15 * time.Second},
		webhookURL: cfg.discordWebhookURL,
	}
}

func (c *discordClient) send(ctx context.Context, content string) error {
	payload, err := json.Marshal(map[string]string{"content": clip(content, discordMessageLimit)})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.webhookURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 400 {
		return nil
	}

	raw, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("discord webhook failed: %d %s", resp.StatusCode, strings.TrimSpace(string(raw)))
}

type bridgeState struct {
	graph   *graphClient
	discord *discordClient
	cfg     config

	subscriptions       map[string]*subscriptionRecord
	forwardedMessageIDs map[string]time.Time
	forwardedOrder      []string
	mu                  sync.Mutex
}

func newBridgeState(cfg config) *bridgeState {
	state := &bridgeState{
		graph:               newGraphClient(cfg),
		discord:             newDiscordClient(cfg),
		cfg:                 cfg,
		subscriptions:       map[string]*subscriptionRecord{},
		forwardedMessageIDs: map[string]time.Time{},
	}
	state.buildSubscriptionConfig()
	return state
}

func (s *bridgeState) buildSubscriptionConfig() {
	userResource := fmt.Sprintf("/users/%s/chats/getAllMessages?model=B", s.cfg.graphUserID)
	s.subscriptions["user-chats"] = &subscriptionRecord{
		Name:                "user-chats",
		Resource:            userResource,
		SubscriptionAPIRoot: s.cfg.graphAPIRoot + "/beta",
	}
	if s.cfg.enableChannelMessages {
		s.subscriptions["teams-channels"] = &subscriptionRecord{
			Name:                "teams-channels",
			Resource:            "/teams/getAllMessages?model=B",
			SubscriptionAPIRoot: s.cfg.graphAPIRoot + "/v1.0",
		}
	}
}

func (s *bridgeState) ensureSubscriptions(ctx context.Context) (map[string]map[string]any, error) {
	results := make(map[string]map[string]any, len(s.subscriptions))
	for _, record := range s.subscriptions {
		if err := s.ensureSubscription(ctx, record); err != nil {
			return nil, err
		}
		results[record.Name] = record.toMap()
	}
	return results, nil
}

func (s *bridgeState) ensureSubscription(ctx context.Context, record *subscriptionRecord) error {
	now := time.Now().UTC()
	if record.SubscriptionID != "" && !record.ExpirationUTC.IsZero() && record.ExpirationUTC.Sub(now) > renewBefore {
		return nil
	}
	if record.SubscriptionID != "" {
		return s.renewSubscription(ctx, record)
	}
	return s.createSubscription(ctx, record)
}

func (s *bridgeState) createSubscription(ctx context.Context, record *subscriptionRecord) error {
	expiration := time.Now().UTC().Add(subscriptionTTL)
	payload := map[string]any{
		"changeType":                "created",
		"notificationUrl":           s.cfg.publicBaseURL + "/graph/notifications",
		"lifecycleNotificationUrl":  s.cfg.publicBaseURL + "/graph/lifecycle",
		"resource":                  record.Resource,
		"expirationDateTime":        expiration.Format(time.RFC3339),
		"clientState":               s.cfg.subscriptionSecret,
		"latestSupportedTlsVersion": "v1_2",
	}

	data, err := s.graph.request(ctx, http.MethodPost, record.SubscriptionAPIRoot+"/subscriptions", payload)
	if err != nil {
		return err
	}
	record.SubscriptionID, _ = data["id"].(string)
	record.ExpirationUTC = parseGraphTime(data["expirationDateTime"])
	log.Printf("created subscription %s expiring at %s", record.Name, record.ExpirationUTC.Format(time.RFC3339))
	return nil
}

func (s *bridgeState) renewSubscription(ctx context.Context, record *subscriptionRecord) error {
	expiration := time.Now().UTC().Add(subscriptionTTL)
	payload := map[string]any{
		"expirationDateTime": expiration.Format(time.RFC3339),
	}
	data, err := s.graph.request(ctx, http.MethodPatch, graphV1+"/subscriptions/"+record.SubscriptionID, payload)
	if err != nil {
		return err
	}
	record.ExpirationUTC = parseGraphTime(data["expirationDateTime"])
	log.Printf("renewed subscription %s until %s", record.Name, record.ExpirationUTC.Format(time.RFC3339))
	return nil
}

func (s *bridgeState) fetchMessage(ctx context.Context, resource string) (map[string]any, error) {
	normalized := resource
	if !strings.HasPrefix(normalized, "/") {
		normalized = "/" + normalized
	}
	endpoint := s.cfg.graphAPIRoot + "/beta" + escapeGraphResource(normalized)
	return s.graph.request(ctx, http.MethodGet, endpoint, nil)
}

func (s *bridgeState) formatMessage(message map[string]any) string {
	messageID, _ := message["id"].(string)
	if messageID == "" {
		return ""
	}
	if s.seenMessage(messageID) {
		return ""
	}

	chatID, _ := message["chatId"].(string)
	if chatID == "" {
		chatID = "unknown-chat"
	}
	fromUser := nestedString(message, "from", "user", "displayName")
	if fromUser == "" {
		fromUser = "Unknown sender"
	}
	content := htmlToText(nestedString(message, "body", "content"))
	if content == "" {
		content = "[non-text message]"
	}
	created, _ := message["createdDateTime"].(string)
	return clip(fmt.Sprintf("Teams | %s | %s | %s\n%s", fromUser, chatID, created, content), discordMessageLimit)
}

func (s *bridgeState) seenMessage(messageID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.forwardedMessageIDs[messageID]; ok {
		return true
	}

	s.forwardedMessageIDs[messageID] = time.Now().UTC()
	s.forwardedOrder = append(s.forwardedOrder, messageID)
	if len(s.forwardedOrder) > 1000 {
		stale := s.forwardedOrder[:500]
		s.forwardedOrder = append([]string(nil), s.forwardedOrder[500:]...)
		for _, id := range stale {
			delete(s.forwardedMessageIDs, id)
		}
	}
	return false
}

func (s *bridgeState) handleNotification(ctx context.Context, item map[string]any) error {
	clientState, _ := item["clientState"].(string)
	if clientState != s.cfg.subscriptionSecret {
		return errors.New("clientState mismatch")
	}

	if changeType, _ := item["changeType"].(string); changeType == "deleted" {
		log.Printf("skipping deleted message notification for %v", item["resource"])
		return nil
	}

	resource, _ := item["resource"].(string)
	if resource == "" {
		return errors.New("notification missing resource")
	}

	message, err := s.fetchMessage(ctx, resource)
	if err != nil {
		return err
	}
	formatted := s.formatMessage(message)
	if formatted == "" {
		return nil
	}
	if err := s.discord.send(ctx, formatted); err != nil {
		return err
	}
	log.Printf("forwarded message %v", message["id"])
	return nil
}

func (s *bridgeState) handleLifecycle(ctx context.Context, item map[string]any) error {
	subscriptionID, _ := item["subscriptionId"].(string)
	log.Printf("received lifecycle event %v for subscription %s", item["lifecycleEvent"], subscriptionID)
	if subscriptionID != "" {
		for _, record := range s.subscriptions {
			if record.SubscriptionID == subscriptionID {
				return s.renewSubscription(ctx, record)
			}
		}
	}
	_, err := s.ensureSubscriptions(ctx)
	return err
}

type server struct {
	state *bridgeState
}

func newServer(state *bridgeState) *server {
	return &server{state: state}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.healthz)
	mux.HandleFunc("/setup", s.setup)
	mux.HandleFunc("/graph/notifications", s.graphNotifications)
	mux.HandleFunc("/graph/lifecycle", s.graphLifecycle)
	return mux
}

func (s *server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) setup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("X-Setup-Token") != s.state.cfg.subscriptionSecret {
		http.Error(w, "invalid setup token", http.StatusUnauthorized)
		return
	}
	results, err := s.state.ensureSubscriptions(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscriptions": results})
}

func (s *server) graphNotifications(w http.ResponseWriter, r *http.Request) {
	if handled := validationResponse(w, r); handled {
		return
	}
	items, ok := decodeNotificationItems(w, r)
	if !ok {
		return
	}
	for _, item := range items {
		if err := s.state.handleNotification(r.Context(), item); err != nil {
			log.Printf("failed to handle notification: %v", err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"received": true})
}

func (s *server) graphLifecycle(w http.ResponseWriter, r *http.Request) {
	if handled := validationResponse(w, r); handled {
		return
	}
	items, ok := decodeNotificationItems(w, r)
	if !ok {
		return
	}
	for _, item := range items {
		if err := s.state.handleLifecycle(r.Context(), item); err != nil {
			log.Printf("failed to handle lifecycle notification: %v", err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"received": true})
}

func validationResponse(w http.ResponseWriter, r *http.Request) bool {
	token := r.URL.Query().Get("validationToken")
	if token == "" {
		return false
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, token)
	return true
}

func decodeNotificationItems(w http.ResponseWriter, r *http.Request) ([]map[string]any, bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, false
	}

	var payload struct {
		Value []map[string]any `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return nil, false
	}
	if payload.Value == nil {
		http.Error(w, "expected a value array", http.StatusBadRequest)
		return nil, false
	}
	return payload.Value, true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("failed to write response: %v", err)
	}
}

func escapeGraphResource(resource string) string {
	var builder strings.Builder
	for _, r := range resource {
		switch {
		case r == '/' || r == '?' || r == '&' || r == '=' || r == ':' || r == '$' || r == '-' || r == '_' || r == '.' || r == '!' || r == '~' || r == '*' || r == '\'' || r == '(' || r == ')':
			builder.WriteRune(r)
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			builder.WriteRune(r)
		default:
			builder.WriteString(url.PathEscape(string(r)))
		}
	}
	return builder.String()
}

func parseGraphTime(value any) time.Time {
	raw, _ := value.(string)
	if raw == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}
	}
	return parsed.UTC()
}

func nestedString(value map[string]any, keys ...string) string {
	var current any = value
	for _, key := range keys {
		next, ok := current.(map[string]any)
		if !ok {
			return ""
		}
		current, ok = next[key]
		if !ok {
			return ""
		}
	}
	result, _ := current.(string)
	return result
}

func htmlToText(content string) string {
	if content == "" {
		return ""
	}
	withBreaks := breakTagPattern.ReplaceAllString(content, "\n")
	withoutTags := htmlTagPattern.ReplaceAllString(withBreaks, "")
	return strings.TrimSpace(html.UnescapeString(withoutTags))
}

func clip(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	if limit <= 0 {
		return ""
	}
	return text[:limit-1] + "…"
}

func startRenewalLoop(ctx context.Context, state *bridgeState) {
	ticker := time.NewTicker(5 * time.Minute)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := state.ensureSubscriptions(ctx); err != nil {
					log.Printf("subscription renewal loop failed: %v", err)
				}
			}
		}
	}()
}

func main() {
	cfg := loadConfig()
	state := newBridgeState(cfg)
	srv := newServer(state)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startRenewalLoop(ctx, state)

	log.Printf("listening on %s", cfg.addr)
	if err := http.ListenAndServe(cfg.addr, srv.routes()); err != nil {
		log.Fatal(err)
	}
}
