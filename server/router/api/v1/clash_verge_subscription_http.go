package v1

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"
	"unicode"

	"github.com/labstack/echo/v4"
	"gopkg.in/yaml.v3"

	"github.com/usememos/memos/store"
)

const (
	defaultClashSubscriptionName   = "Clash Verge Subscription"
	maxSubscriptionBytes           = 8 * 1024 * 1024
	clashSubscriptionCacheDir      = "clash_verge_subscription_cache"
	clashSubscriptionSourceURL     = "url"
	clashSubscriptionSourceContent = "content"
)

var (
	clashBuiltinPolicies = []string{"DIRECT", "REJECT", "REJECT-DROP", "COMPATIBLE", "PASS", "PASS-RULE"}
	privateCIDRs         = mustParseCIDRs(
		"0.0.0.0/8",
		"100.64.0.0/10",
		"198.18.0.0/15",
		"127.0.0.0/8",
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"169.254.0.0/16",
		"::1/128",
		"fc00::/7",
		"fe80::/10",
	)
)

func (s *APIV1Service) handleFilteredClashVergeSubscription(c echo.Context) error {
	ctx := c.Request().Context()
	currentUser, err := s.getCurrentUserFromSubscriptionRequest(ctx, c.Request())
	if err != nil || currentUser == nil {
		return c.JSON(http.StatusUnauthorized, map[string]string{
			"error": "unauthorized",
		})
	}

	source := strings.TrimSpace(c.QueryParam("source"))
	if source == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "missing required query parameter: source",
		})
	}
	sourceURL, err := validateSubscriptionSourceURL(ctx, source)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": err.Error(),
		})
	}

	payload, err := fetchSubscriptionContent(ctx, sourceURL.String())
	if err != nil {
		return c.JSON(http.StatusBadGateway, map[string]string{
			"error": err.Error(),
		})
	}

	filteredContent, err := prepareClashSubscriptionContent(payload, strings.TrimSpace(c.QueryParam("proxy_group")), c.QueryParam("include"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": err.Error(),
		})
	}
	return writeClashSubscriptionConfig(c, c.QueryParam("name"), filteredContent)
}

func writeClashSubscriptionConfig(c echo.Context, name string, content []byte) error {
	filename := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, name))
	filename = strings.Trim(filename, ". ")
	if filename == "" {
		filename = defaultClashSubscriptionName
	}
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".yaml", ".yml":
	default:
		filename += ".yaml"
	}
	c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	c.Response().Header().Set("Referrer-Policy", "no-referrer")
	c.Response().Header().Set(echo.HeaderContentDisposition, mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	return c.Blob(http.StatusOK, "text/yaml; charset=utf-8", content)
}

type upsertClashVergeSubscriptionRequest struct {
	Name                  string `json:"name"`
	SourceType            string `json:"source_type"`
	Source                string `json:"source"`
	Content               string `json:"content"`
	Include               string `json:"include"`
	ProxyGroup            string `json:"proxy_group,omitempty"`
	AutoUpdate            *bool  `json:"auto_update"`
	UpdateIntervalSeconds *int64 `json:"update_interval_seconds"`
}

type clashVergeSubscriptionResponse struct {
	ID                    string `json:"id"`
	Name                  string `json:"name"`
	SourceType            string `json:"source_type"`
	Source                string `json:"source"`
	Content               string `json:"content,omitempty"`
	Include               string `json:"include"`
	ProxyGroup            string `json:"proxy_group,omitempty"`
	AutoUpdate            bool   `json:"auto_update"`
	UpdateIntervalSeconds int64  `json:"update_interval_seconds"`
	LastRefreshTs         int64  `json:"last_refresh_ts"`
	LastRefreshError      string `json:"last_refresh_error,omitempty"`
	PublicURL             string `json:"public_url"`
	CreatedTs             int64  `json:"created_ts"`
	UpdatedTs             int64  `json:"updated_ts"`
}

func (s *APIV1Service) listClashVergeSubscriptions(c echo.Context) error {
	ctx := c.Request().Context()
	currentUser, err := s.getCurrentUserFromRequest(ctx, c.Request())
	if err != nil || currentUser == nil {
		return c.JSON(http.StatusUnauthorized, map[string]string{
			"error": "unauthorized",
		})
	}

	list, err := s.clashSubscriptionStore.ListByUser(currentUser.ID)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "failed to list subscriptions",
		})
	}
	response := make([]*clashVergeSubscriptionResponse, 0, len(list))
	for _, item := range list {
		response = append(response, convertClashVergeSubscriptionToResponse(c, item))
	}
	return c.JSON(http.StatusOK, map[string]any{
		"subscriptions": response,
	})
}

func (s *APIV1Service) createClashVergeSubscription(c echo.Context) error {
	ctx := c.Request().Context()
	currentUser, err := s.getCurrentUserFromRequest(ctx, c.Request())
	if err != nil || currentUser == nil {
		return c.JSON(http.StatusUnauthorized, map[string]string{
			"error": "unauthorized",
		})
	}

	request := &upsertClashVergeSubscriptionRequest{}
	if err := decodeStrictJSONBody(c.Request().Body, request); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "invalid request body",
		})
	}

	item, err := s.validateAndNormalizeClashVergeSubscriptionInput(ctx, request)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": err.Error(),
		})
	}

	created, err := s.clashSubscriptionStore.Create(currentUser.ID, item.Name, item.SourceType, item.Source, item.Content, item.Include, item.ProxyGroup, *item.AutoUpdate, *item.UpdateIntervalSeconds)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "failed to create subscription",
		})
	}
	if _, err := s.refreshClashSubscriptionCache(ctx, created); err != nil {
		_, _ = s.clashSubscriptionStore.UpdateRefreshState(created.ID, 0, err.Error())
		_, _ = s.clashSubscriptionStore.Delete(created.ID, currentUser.ID)
		_ = s.removeClashSubscriptionCache(created.ID)
		return c.JSON(http.StatusBadGateway, map[string]string{
			"error": fmt.Sprintf("failed to fetch source subscription: %v", err),
		})
	}
	created, _ = s.clashSubscriptionStore.Get(created.ID)
	return c.JSON(http.StatusOK, convertClashVergeSubscriptionToResponse(c, created))
}

func (s *APIV1Service) updateClashVergeSubscription(c echo.Context) error {
	ctx := c.Request().Context()
	currentUser, err := s.getCurrentUserFromRequest(ctx, c.Request())
	if err != nil || currentUser == nil {
		return c.JSON(http.StatusUnauthorized, map[string]string{
			"error": "unauthorized",
		})
	}

	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "missing subscription id",
		})
	}

	request := &upsertClashVergeSubscriptionRequest{}
	if err := decodeStrictJSONBody(c.Request().Body, request); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "invalid request body",
		})
	}
	item, err := s.validateAndNormalizeClashVergeSubscriptionInput(ctx, request)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": err.Error(),
		})
	}

	// Check ownership before fetching any replacement profile.
	current, err := s.clashSubscriptionStore.Get(id)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to load subscription"})
	}
	if current == nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "subscription not found"})
	}
	if current.UserID != currentUser.ID {
		return c.JSON(http.StatusForbidden, map[string]string{"error": "permission denied"})
	}
	content, err := loadClashSubscriptionContent(ctx, item.SourceType, item.Source, item.Content, item.ProxyGroup, item.Include)
	if err != nil {
		return c.JSON(http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("failed to refresh subscription cache: %v", err)})
	}

	updated, err := s.clashSubscriptionStore.Update(id, currentUser.ID, item.Name, item.SourceType, item.Source, item.Content, item.Include, item.ProxyGroup, *item.AutoUpdate, *item.UpdateIntervalSeconds)
	if err != nil {
		if stderrors.Is(err, errClashSubscriptionPermissionDenied) {
			return c.JSON(http.StatusForbidden, map[string]string{
				"error": "permission denied",
			})
		}
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "failed to update subscription",
		})
	}
	if updated == nil {
		return c.JSON(http.StatusNotFound, map[string]string{
			"error": "subscription not found",
		})
	}
	if err := s.saveClashSubscriptionCache(updated.ID, content); err != nil {
		_, _ = s.clashSubscriptionStore.UpdateRefreshState(updated.ID, 0, err.Error())
		return c.JSON(http.StatusBadGateway, map[string]string{
			"error": fmt.Sprintf("failed to refresh subscription cache: %v", err),
		})
	}
	updated, _ = s.clashSubscriptionStore.Get(updated.ID)
	return c.JSON(http.StatusOK, convertClashVergeSubscriptionToResponse(c, updated))
}

func (s *APIV1Service) deleteClashVergeSubscription(c echo.Context) error {
	ctx := c.Request().Context()
	currentUser, err := s.getCurrentUserFromRequest(ctx, c.Request())
	if err != nil || currentUser == nil {
		return c.JSON(http.StatusUnauthorized, map[string]string{
			"error": "unauthorized",
		})
	}
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "missing subscription id",
		})
	}

	deleted, err := s.clashSubscriptionStore.Delete(id, currentUser.ID)
	if err != nil {
		if stderrors.Is(err, errClashSubscriptionPermissionDenied) {
			return c.JSON(http.StatusForbidden, map[string]string{
				"error": "permission denied",
			})
		}
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "failed to delete subscription",
		})
	}
	if !deleted {
		return c.JSON(http.StatusNotFound, map[string]string{
			"error": "subscription not found",
		})
	}
	_ = s.removeClashSubscriptionCache(id)
	return c.NoContent(http.StatusNoContent)
}

func (s *APIV1Service) getClashVergeSubscriptionConfig(c echo.Context) error {
	ctx := c.Request().Context()
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "missing subscription id",
		})
	}
	item, err := s.clashSubscriptionStore.Get(id)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "failed to load subscription",
		})
	}
	if item == nil {
		return c.JSON(http.StatusNotFound, map[string]string{
			"error": "subscription not found",
		})
	}

	cachedContent, _ := s.readClashSubscriptionCache(item.ID)
	shouldRefresh := len(cachedContent) == 0 || s.shouldRefreshSubscription(item)
	if shouldRefresh {
		refreshedContent, err := s.refreshClashSubscriptionCache(ctx, item)
		if err == nil {
			cachedContent = refreshedContent
		} else if len(cachedContent) == 0 {
			_, _ = s.clashSubscriptionStore.UpdateRefreshState(item.ID, 0, err.Error())
			return c.JSON(http.StatusBadGateway, map[string]string{
				"error": err.Error(),
			})
		} else {
			_, _ = s.clashSubscriptionStore.UpdateRefreshState(item.ID, 0, err.Error())
			c.Response().Header().Set("X-Memos-Subscription-Stale", "true")
		}
	}
	if len(cachedContent) == 0 {
		return c.JSON(http.StatusBadGateway, map[string]string{
			"error": "subscription cache is empty",
		})
	}
	return writeClashSubscriptionConfig(c, item.Name, cachedContent)
}

func (s *APIV1Service) validateAndNormalizeClashVergeSubscriptionInput(ctx context.Context, request *upsertClashVergeSubscriptionRequest) (*upsertClashVergeSubscriptionRequest, error) {
	if request == nil {
		return nil, fmt.Errorf("empty request")
	}
	sourceType := strings.TrimSpace(request.SourceType)
	if sourceType == "" {
		sourceType = clashSubscriptionSourceURL
	}
	if sourceType != clashSubscriptionSourceURL && sourceType != clashSubscriptionSourceContent {
		return nil, fmt.Errorf("unsupported source type")
	}
	source := strings.TrimSpace(request.Source)
	content := strings.TrimSpace(request.Content)
	if sourceType == clashSubscriptionSourceURL {
		if source == "" {
			return nil, fmt.Errorf("missing required field: source")
		}
		if _, err := validateSubscriptionSourceURL(ctx, source); err != nil {
			return nil, err
		}
		if content != "" {
			return nil, fmt.Errorf("content is only supported for content imports")
		}
	} else {
		if content == "" {
			return nil, fmt.Errorf("missing required field: content")
		}
		if len(content) > maxSubscriptionBytes {
			return nil, fmt.Errorf("subscription content is too large")
		}
		if err := validateClashYAMLContent([]byte(content)); err != nil {
			return nil, err
		}
		source = ""
	}
	include := strings.TrimSpace(request.Include)
	name := strings.TrimSpace(request.Name)
	if name == "" {
		name = defaultClashSubscriptionName
	}
	if len(name) > 120 {
		return nil, fmt.Errorf("name is too long")
	}
	autoUpdate := true
	if request.AutoUpdate != nil {
		autoUpdate = *request.AutoUpdate
	}
	intervalSeconds := int64(0)
	if request.UpdateIntervalSeconds != nil {
		intervalSeconds = *request.UpdateIntervalSeconds
	}
	if sourceType == clashSubscriptionSourceContent {
		autoUpdate = false
		intervalSeconds = 0
	} else if autoUpdate {
		if intervalSeconds == 0 {
			intervalSeconds = defaultClashSubscriptionUpdateIntervalSeconds
		}
		if intervalSeconds < minClashSubscriptionUpdateIntervalSeconds || intervalSeconds > maxClashSubscriptionUpdateIntervalSeconds {
			return nil, fmt.Errorf("update interval must be between %d and %d seconds", minClashSubscriptionUpdateIntervalSeconds, maxClashSubscriptionUpdateIntervalSeconds)
		}
	} else {
		intervalSeconds = 0
	}
	return &upsertClashVergeSubscriptionRequest{
		Name:                  name,
		SourceType:            sourceType,
		Source:                source,
		Content:               content,
		Include:               include,
		ProxyGroup:            strings.TrimSpace(request.ProxyGroup),
		AutoUpdate:            &autoUpdate,
		UpdateIntervalSeconds: &intervalSeconds,
	}, nil
}

func validateClashYAMLContent(payload []byte) error {
	root := map[string]any{}
	if err := yaml.Unmarshal(payload, &root); err != nil {
		return fmt.Errorf("content import only supports Clash YAML")
	}
	if _, ok := root["proxy-groups"].([]any); !ok {
		return fmt.Errorf("content import only supports Clash YAML with proxy-groups")
	}
	if _, ok := root["proxies"].([]any); !ok {
		return fmt.Errorf("content import only supports Clash YAML with proxies")
	}
	return nil
}

func convertClashVergeSubscriptionToResponse(c echo.Context, item *ClashVergeSubscription) *clashVergeSubscriptionResponse {
	return &clashVergeSubscriptionResponse{
		ID:                    item.ID,
		Name:                  item.Name,
		SourceType:            item.SourceType,
		Source:                item.Source,
		Content:               item.Content,
		Include:               item.Include,
		ProxyGroup:            item.ProxyGroup,
		AutoUpdate:            item.AutoUpdate,
		UpdateIntervalSeconds: item.UpdateIntervalSeconds,
		LastRefreshTs:         item.LastRefreshTs,
		LastRefreshError:      item.LastRefreshError,
		PublicURL:             buildClashVergeSubscriptionPublicURL(c, item.ID),
		CreatedTs:             item.CreatedTs,
		UpdatedTs:             item.UpdatedTs,
	}
}

func buildClashVergeSubscriptionPublicURL(c echo.Context, id string) string {
	request := c.Request()
	scheme := request.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		scheme = request.URL.Scheme
	}
	if scheme == "" {
		if request.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	host := request.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = request.Host
	}
	return fmt.Sprintf("%s://%s/api/v1/clash-verge/subscriptions/%s/config", scheme, host, id)
}

func (s *APIV1Service) shouldRefreshSubscription(item *ClashVergeSubscription) bool {
	if item == nil {
		return false
	}
	if !item.AutoUpdate {
		return false
	}
	if item.LastRefreshTs == 0 {
		return true
	}
	if item.UpdateIntervalSeconds <= 0 {
		return false
	}
	return time.Now().Unix()-item.LastRefreshTs >= item.UpdateIntervalSeconds
}

func (s *APIV1Service) refreshClashSubscriptionCache(ctx context.Context, item *ClashVergeSubscription) ([]byte, error) {
	if item == nil {
		return nil, fmt.Errorf("subscription is nil")
	}
	content, err := loadClashSubscriptionContent(ctx, item.SourceType, item.Source, item.Content, item.ProxyGroup, item.Include)
	if err != nil {
		return nil, err
	}
	if err := s.saveClashSubscriptionCache(item.ID, content); err != nil {
		return nil, err
	}
	return content, nil
}

func loadClashSubscriptionContent(ctx context.Context, sourceType, source, content string, proxyGroup string, include string) ([]byte, error) {
	if sourceType == clashSubscriptionSourceContent {
		return prepareClashSubscriptionContent([]byte(content), proxyGroup, include)
	}
	sourceURL, err := validateSubscriptionSourceURL(ctx, source)
	if err != nil {
		return nil, err
	}
	payload, err := fetchSubscriptionContent(ctx, sourceURL.String())
	if err != nil {
		return nil, err
	}
	return prepareClashSubscriptionContent(payload, proxyGroup, include)
}

func (s *APIV1Service) saveClashSubscriptionCache(id string, content []byte) error {
	if err := s.writeClashSubscriptionCache(id, content); err != nil {
		return err
	}
	_, _ = s.clashSubscriptionStore.UpdateRefreshState(id, time.Now().Unix(), "")
	return nil
}

func (s *APIV1Service) getClashSubscriptionCachePath(id string) string {
	return filepath.Join(s.Profile.Data, clashSubscriptionCacheDir, fmt.Sprintf("%s.yaml", id))
}

func (s *APIV1Service) readClashSubscriptionCache(id string) ([]byte, error) {
	path := s.getClashSubscriptionCachePath(id)
	content, err := os.ReadFile(path)
	if err != nil {
		if stderrors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return content, nil
}

func (s *APIV1Service) writeClashSubscriptionCache(id string, content []byte) error {
	cachePath := s.getClashSubscriptionCachePath(id)
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(cachePath), ".subscription-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(content)
	closeErr := tmp.Close()
	if err := stderrors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), cachePath)
}

func (s *APIV1Service) removeClashSubscriptionCache(id string) error {
	cachePath := s.getClashSubscriptionCachePath(id)
	err := os.Remove(cachePath)
	if err != nil && !stderrors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *APIV1Service) getCurrentUserFromSubscriptionRequest(ctx context.Context, request *http.Request) (*store.User, error) {
	token := strings.TrimSpace(request.URL.Query().Get("access_token"))
	if token == "" {
		token = strings.TrimSpace(request.URL.Query().Get("token"))
	}
	if token == "" {
		return s.getCurrentUserFromRequest(ctx, request)
	}
	cloned := request.Clone(ctx)
	cloned.Header = request.Header.Clone()
	cloned.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
	return s.getCurrentUserFromRequest(ctx, cloned)
}

func parseIncludeKeywords(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == ';'
	})
	keywordMap := make(map[string]struct{})
	keywords := make([]string, 0, len(parts))
	for _, part := range parts {
		keyword := strings.TrimSpace(part)
		if keyword == "" {
			continue
		}
		lowerKeyword := strings.ToLower(keyword)
		if _, exists := keywordMap[lowerKeyword]; exists {
			continue
		}
		keywordMap[lowerKeyword] = struct{}{}
		keywords = append(keywords, keyword)
	}
	return keywords
}

func decodeStrictJSONBody(body io.Reader, target any) error {
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("unexpected extra JSON content")
		}
		return err
	}
	return nil
}

func validateSubscriptionSourceURL(ctx context.Context, rawURL string) (*url.URL, error) {
	parsedURL, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid source URL: %w", err)
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return nil, fmt.Errorf("unsupported source URL scheme: %s", parsedURL.Scheme)
	}
	host := parsedURL.Hostname()
	if host == "" {
		return nil, fmt.Errorf("invalid source URL host")
	}
	if isLocalHostname(host) {
		return nil, fmt.Errorf("source URL host is not allowed")
	}

	if ip := net.ParseIP(host); ip != nil {
		if isPrivateIP(ip) {
			return nil, fmt.Errorf("source URL host is not allowed")
		}
		return parsedURL, nil
	}

	resolveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ipAddrs, err := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve source URL host: %w", err)
	}
	for _, ipAddr := range ipAddrs {
		if isPrivateIP(ipAddr.IP) {
			return nil, fmt.Errorf("source URL host is not allowed")
		}
	}
	return parsedURL, nil
}

func fetchSubscriptionContent(ctx context.Context, sourceURL string) ([]byte, error) {
	if _, err := validateSubscriptionSourceURL(ctx, sourceURL); err != nil {
		return nil, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build request: %w", err)
	}
	request.Header.Set("User-Agent", "memos-clash-verge-filter/1.0")
	client := newSubscriptionHTTPClient()
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch source subscription: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("source subscription returned status %d", response.StatusCode)
	}

	limitedReader := io.LimitReader(response.Body, maxSubscriptionBytes+1)
	payload, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, fmt.Errorf("failed to read source subscription: %w", err)
	}
	if len(payload) > maxSubscriptionBytes {
		return nil, fmt.Errorf("source subscription is too large")
	}
	return payload, nil
}

func prepareClashSubscriptionContent(payload []byte, proxyGroup string, include string) ([]byte, error) {
	root := map[string]any{}
	if err := yaml.Unmarshal(payload, &root); err != nil {
		return nil, fmt.Errorf("failed to parse subscription YAML: %w", err)
	}
	repaired, err := repairClashProxyReferences(root)
	if err != nil {
		return nil, err
	}
	keywords := parseIncludeKeywords(include)
	filter := len(keywords) > 0 && proxyGroup != ""
	if filter {
		if err := filterSubscriptionGroups(root, keywords, proxyGroup); err != nil {
			return nil, err
		}
	} else {
		_, hasProxies := root["proxies"].([]any)
		_, hasProviders := root["proxy-providers"].(map[string]any)
		if !hasProxies && !hasProviders {
			return nil, fmt.Errorf("invalid subscription: missing proxies or proxy-providers")
		}
	}
	dns, _ := root["dns"].(map[string]any)
	dnsRepaired := repairClashDNS(dns)
	if !filter && !repaired && !dnsRepaired {
		return payload, nil
	}
	output, err := yaml.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal subscription: %w", err)
	}
	return output, nil
}

func repairClashProxyReferences(root map[string]any) (bool, error) {
	proxies, _ := root["proxies"].([]any)
	unique := make([]any, 0, len(proxies))
	byName := make(map[string]map[string]any, len(proxies))
	for _, raw := range proxies {
		proxy, _ := raw.(map[string]any)
		name, _ := proxy["name"].(string)
		if name != "" {
			if previous, exists := byName[name]; exists {
				if !reflect.DeepEqual(previous, proxy) {
					return false, fmt.Errorf("duplicate proxy %q has conflicting definitions", name)
				}
				continue
			}
			byName[name] = proxy
		}
		unique = append(unique, raw)
	}
	changed := len(unique) != len(proxies)
	if changed {
		root["proxies"] = unique
	}

	groups, _ := root["proxy-groups"].([]any)
	known := getProxyNameSet(groups)
	for name := range byName {
		known[name] = struct{}{}
	}
	for _, name := range clashBuiltinPolicies {
		known[name] = struct{}{}
	}
	for _, raw := range groups {
		group, _ := raw.(map[string]any)
		members, _ := group["proxies"].([]any)
		valid := make([]any, 0, len(members))
		hasNonDirect := false
		for _, member := range members {
			name, _ := member.(string)
			if _, exists := known[name]; exists {
				valid = append(valid, member)
				hasNonDirect = hasNonDirect || name != "DIRECT"
			}
		}
		if len(valid) == len(members) {
			continue
		}
		switch group["type"] {
		case "select", "fallback", "url-test", "load-balance":
		default:
			return false, fmt.Errorf("proxy group %q has invalid members that cannot be safely removed", group["name"])
		}
		if !hasNonDirect {
			return false, fmt.Errorf("proxy group %q has invalid members and no usable alternative", group["name"])
		}
		group["proxies"] = valid
		changed = true
	}
	return changed, nil
}

func repairClashDNS(dns map[string]any) bool {
	changed := false
	for _, key := range []string{"nameserver", "fallback", "proxy-server-nameserver", "direct-nameserver"} {
		if value, repaired := repairClashDoHEndpoints(dns[key]); repaired {
			dns[key] = value
			changed = true
		}
	}
	for _, key := range []string{"nameserver-policy", "proxy-server-nameserver-policy"} {
		policy, _ := dns[key].(map[string]any)
		for domain, upstream := range policy {
			if value, repaired := repairClashDoHEndpoints(upstream); repaired {
				policy[domain] = value
				changed = true
			}
		}
	}
	return changed
}

func repairClashDoHEndpoints(value any) (any, bool) {
	switch upstream := value.(type) {
	case string:
		endpoint, err := url.Parse(upstream)
		if err != nil || endpoint.Scheme != "https" || endpoint.User != nil ||
			(endpoint.EscapedPath() != "" && endpoint.EscapedPath() != "/") {
			return value, false
		}
		switch strings.ToLower(endpoint.Host) {
		case "alidns.com":
			endpoint.Host = "dns.alidns.com"
		case "dns.alidns.com", "doh.pub", "cloudflare-dns.com", "dns.google":
		default:
			return value, false
		}
		endpoint.Path = "/dns-query"
		return endpoint.String(), true
	case []any:
		changed := false
		for i, item := range upstream {
			if endpoint, repaired := repairClashDoHEndpoints(item); repaired {
				upstream[i] = endpoint
				changed = true
			}
		}
		return upstream, changed
	default:
		return value, false
	}
}

func filterSubscriptionGroups(root map[string]any, includeKeywords []string, groupNames string) error {
	proxyNames := getProxyNameSet(root["proxies"])
	proxyGroups, ok := root["proxy-groups"].([]any)
	if !ok {
		return fmt.Errorf("invalid subscription: missing proxy-groups")
	}

	policyNames := getProxyNameSet(proxyGroups)
	groupsByName := make(map[string]map[string]any, len(policyNames))
	for _, proxyGroupRaw := range proxyGroups {
		proxyGroup, ok := proxyGroupRaw.(map[string]any)
		if !ok {
			continue
		}
		name, _ := proxyGroup["name"].(string)
		groupsByName[name] = proxyGroup
	}
	for _, name := range clashBuiltinPolicies {
		policyNames[name] = struct{}{}
	}

	requestedGroups := []string{groupNames}
	if _, exactMatch := groupsByName[groupNames]; !exactMatch {
		requestedGroups = strings.FieldsFunc(groupNames, func(r rune) bool {
			return r == ',' || r == '，' || r == '\n'
		})
	}
	filteredGroups := make(map[string]struct{}, len(requestedGroups))
	for _, groupName := range requestedGroups {
		groupName = strings.TrimSpace(groupName)
		if groupName == "" {
			continue
		}
		if _, alreadyFiltered := filteredGroups[groupName]; alreadyFiltered {
			continue
		}
		proxyGroup, ok := groupsByName[groupName]
		if !ok {
			return fmt.Errorf("proxy group %q was not found", groupName)
		}
		filteredProxies, matched, hasNodes := filterProxyNameList(proxyGroup["proxies"], proxyNames, policyNames, includeKeywords)
		if matched == 0 && hasNodes {
			return fmt.Errorf("no node in proxy group %q matched include keywords", groupName)
		}
		if len(filteredProxies) == 0 {
			return fmt.Errorf("proxy group %q has no usable members after filtering", groupName)
		}
		proxyGroup["proxies"] = filteredProxies
		filteredGroups[groupName] = struct{}{}
	}
	if len(filteredGroups) == 0 {
		return fmt.Errorf("no proxy group name was provided")
	}
	return nil
}

func filterProxyNameList(raw any, proxyNameSet, policyNames map[string]struct{}, includeKeywords []string) ([]string, int, bool) {
	proxyList, ok := raw.([]any)
	if !ok {
		return nil, 0, false
	}

	filtered := make([]string, 0, len(proxyList))
	filteredSet := make(map[string]struct{})
	matched := 0
	hasNodes := false
	for _, proxyItem := range proxyList {
		proxyName, ok := proxyItem.(string)
		if !ok || proxyName == "DIRECT" {
			continue
		}
		if _, exists := filteredSet[proxyName]; exists {
			continue
		}
		if _, exists := policyNames[proxyName]; !exists {
			if _, exists := proxyNameSet[proxyName]; !exists {
				continue
			}
			hasNodes = true
			if !matchesIncludeKeywords(proxyName, includeKeywords) {
				continue
			}
			matched++
		}
		filteredSet[proxyName] = struct{}{}
		filtered = append(filtered, proxyName)
	}
	return filtered, matched, hasNodes
}

func getProxyNameSet(raw any) map[string]struct{} {
	nameSet := make(map[string]struct{})
	proxies, ok := raw.([]any)
	if !ok {
		return nameSet
	}
	for _, proxyRaw := range proxies {
		proxy, ok := proxyRaw.(map[string]any)
		if !ok {
			continue
		}
		name, ok := proxy["name"].(string)
		if !ok || strings.TrimSpace(name) == "" {
			continue
		}
		nameSet[name] = struct{}{}
	}
	return nameSet
}

func matchesIncludeKeywords(proxyName string, includeKeywords []string) bool {
	normalizedName := strings.ToLower(proxyName)
	for _, keyword := range includeKeywords {
		if strings.Contains(normalizedName, strings.ToLower(keyword)) {
			return true
		}
	}
	return false
}

func mustParseCIDRs(cidrs ...string) []*net.IPNet {
	parsed := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, ipnet, err := net.ParseCIDR(cidr)
		if err != nil {
			slog.Error("failed to parse CIDR", "cidr", cidr, "error", err)
			continue
		}
		parsed = append(parsed, ipnet)
	}
	return parsed
}

func isPrivateIP(ip net.IP) bool {
	if !ip.IsGlobalUnicast() {
		return true
	}
	for _, cidr := range privateCIDRs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

func isLocalHostname(hostname string) bool {
	normalized := strings.ToLower(strings.TrimSpace(hostname))
	return normalized == "localhost" || strings.HasSuffix(normalized, ".local")
}
