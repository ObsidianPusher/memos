package v1

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/usememos/memos/store"
)

type relayScore struct {
	TestedAt int64   `json:"tested_at"`
	Score    float64 `json:"score"`
	Count    int64   `json:"count,omitempty"`
}

type relayTest struct {
	History         []relayScore `json:"history,omitempty"`
	ID              string       `json:"id"`
	UserID          int32        `json:"user_id"`
	Name            string       `json:"name"`
	URL             string       `json:"url"`
	Key             string       `json:"key,omitempty"`
	Model           string       `json:"model"`
	Interval        int64        `json:"interval_seconds"`
	TestedAt        int64        `json:"tested_at"`
	LatencyMS       int64        `json:"latency_ms"`
	FirstTokenMS    int64        `json:"first_token_ms"`
	TokensPerSecond float64      `json:"tokens_per_second"`
	OutputTokens    int          `json:"output_tokens"`
	InputTokens     int          `json:"input_tokens"`
	Score           float64      `json:"score"`
	Error           string       `json:"error,omitempty"`
}

// Retain the rolling week plus at least ten results for infrequently tested relays.
func (r *relayTest) recordScore(previous *relayTest) {
	history := append([]relayScore(nil), previous.History...)
	if len(history) == 0 && previous.TestedAt > 0 {
		history = append(history, relayScore{TestedAt: previous.TestedAt, Score: previous.Score})
	}
	if n := len(history); n > 0 && history[n-1].TestedAt == r.TestedAt && history[n-1].Score == r.Score {
		if history[n-1].Count == 0 {
			history[n-1].Count = 1
		}
		history[n-1].Count++
	} else {
		history = append(history, relayScore{TestedAt: r.TestedAt, Score: r.Score})
	}
	retained := make([]relayScore, 0, len(history))
	remaining := int64(10)
	for i := len(history) - 1; i >= 0; i-- {
		sample := history[i]
		if remaining > 0 || sample.TestedAt >= r.TestedAt-7*86400 {
			retained = append(retained, sample)
		}
		remaining -= sample.count()
	}
	for i, j := 0, len(retained)-1; i < j; i, j = i+1, j-1 {
		retained[i], retained[j] = retained[j], retained[i]
	}
	r.History = retained
}

func (s relayScore) count() int64 {
	if s.Count > 0 {
		return s.Count
	}
	return 1
}

func (r *relayTest) averageScores(now int64) (*float64, *float64) {
	history := r.History
	if len(history) == 0 && r.TestedAt > 0 {
		history = []relayScore{{TestedAt: r.TestedAt, Score: r.Score}}
	}
	if len(history) == 0 {
		return nil, nil
	}
	var lastSum, weekSum float64
	var lastCount, weekCount int64
	for i := len(history) - 1; i >= 0; i-- {
		sample := history[i]
		count := sample.count()
		if lastCount < 10 {
			n := min(count, 10-lastCount)
			lastSum += sample.Score * float64(n)
			lastCount += n
		}
		if sample.TestedAt >= now-7*86400 && sample.TestedAt <= now {
			weekSum += sample.Score * float64(count)
			weekCount += count
		}
	}
	last := lastSum / float64(lastCount)
	if weekCount == 0 {
		return &last, nil
	}
	week := weekSum / float64(weekCount)
	return &last, &week
}

type relayTestView struct {
	relayTest
	Last10AverageScore *float64 `json:"last_10_average_score"`
	WeekAverageScore   *float64 `json:"week_average_score"`
}

type relayInput struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Key      string `json:"key"`
	Model    string `json:"model"`
	Interval int64  `json:"interval_seconds"`
}

func validateRelayURL(ctx context.Context, raw string) error {
	if len(raw) > 2048 {
		return fmt.Errorf("relay URL is too long")
	}
	u, err := validateSubscriptionSourceURL(ctx, raw)
	if err != nil {
		return fmt.Errorf("invalid public relay URL")
	}
	if u.Scheme != "https" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("use a public HTTPS base URL without query or credentials")
	}
	return nil
}

func newRelayHTTPClient() *http.Client {
	client := newSubscriptionHTTPClient()
	client.Timeout = 60 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

func (s *APIV1Service) listRelayModels(c echo.Context) error {
	if _, err := s.relayUser(c); err != nil {
		return err
	}
	var input struct {
		URL string `json:"url"`
		Key string `json:"key"`
	}
	if err := decodeStrictJSONBody(http.MaxBytesReader(c.Response(), c.Request().Body, 16<<10), &input); err != nil {
		return echo.NewHTTPError(400, "invalid request")
	}
	input.URL = strings.TrimRight(strings.TrimSpace(input.URL), "/")
	input.Key = strings.TrimSpace(input.Key)
	if err := validateRelayURL(c.Request().Context(), input.URL); err != nil {
		return echo.NewHTTPError(400, err.Error())
	}
	if input.Key == "" || len(input.Key) > 4096 || strings.ContainsAny(input.Key, "\r\n") {
		return echo.NewHTTPError(400, "invalid API key")
	}
	req, err := http.NewRequestWithContext(c.Request().Context(), http.MethodGet, input.URL+"/models", nil)
	if err != nil {
		return echo.NewHTTPError(400, "invalid URL")
	}
	req.Header.Set("Authorization", "Bearer "+input.Key)
	client := newRelayHTTPClient()
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return echo.NewHTTPError(502, "model request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return echo.NewHTTPError(502, fmt.Sprintf("model request returned HTTP %d", resp.StatusCode))
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return echo.NewHTTPError(502, "invalid model list")
	}
	models := []string{}
	for _, m := range body.Data {
		if m.ID != "" && len(m.ID) <= 100 {
			models = append(models, m.ID)
		}
	}
	sort.Strings(models)
	return c.JSON(200, map[string]any{"models": models})
}

type relayTestStore struct {
	mu      sync.Mutex
	path    string
	loaded  bool
	items   map[string]*relayTest
	running map[string]bool
}

func newRelayTestStore(path string) *relayTestStore {
	return &relayTestStore{path: path, items: map[string]*relayTest{}, running: map[string]bool{}}
}

func (s *relayTestStore) load() error {
	if s.loaded {
		return nil
	}
	b, err := os.ReadFile(s.path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(b) > 0 {
		var items []*relayTest
		if err := json.Unmarshal(b, &items); err != nil {
			return err
		}
		for _, item := range items {
			if item != nil {
				s.items[item.ID] = item
			}
		}
	}
	s.loaded = true
	return nil
}

func (s *relayTestStore) save() error {
	items := make([]*relayTest, 0, len(s.items))
	for _, item := range s.items {
		items = append(items, item)
	}
	b, err := json.Marshal(items)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".relay-tests-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
}

func (s *APIV1Service) relayUser(c echo.Context) (int32, error) {
	u, err := s.getCurrentUserFromRequest(c.Request().Context(), c.Request())
	if err != nil || u == nil {
		return 0, echo.NewHTTPError(http.StatusUnauthorized, "unauthorized")
	}
	return u.ID, nil
}

func (s *APIV1Service) listRelayTests(c echo.Context) error {
	uid, err := s.relayUser(c)
	if err != nil {
		return err
	}
	s.relayStore.mu.Lock()
	defer s.relayStore.mu.Unlock()
	if err := s.relayStore.load(); err != nil {
		return echo.NewHTTPError(500, "failed to load relay tests")
	}
	items := []relayTestView{}
	now := time.Now().Unix()
	for _, item := range s.relayStore.items {
		if item.UserID == uid {
			copy := *item
			copy.Key = ""
			last10, week := item.averageScores(now)
			copy.History = nil
			items = append(items, relayTestView{copy, last10, week})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Score == items[j].Score {
			return items[i].ID < items[j].ID
		}
		return items[i].Score > items[j].Score
	})
	return c.JSON(200, map[string]any{"relays": items})
}

func (s *APIV1Service) getRelayKey(c echo.Context) error {
	uid, err := s.relayUser(c)
	if err != nil {
		return err
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	s.relayStore.mu.Lock()
	defer s.relayStore.mu.Unlock()
	if err := s.relayStore.load(); err != nil {
		return echo.NewHTTPError(500, "failed to load relay tests")
	}
	item := s.relayStore.items[c.Param("id")]
	if item == nil || item.UserID != uid {
		return echo.NewHTTPError(404)
	}
	return c.JSON(200, map[string]string{"key": item.Key})
}

func (s *APIV1Service) createRelayTest(c echo.Context) error {
	uid, err := s.relayUser(c)
	if err != nil {
		return err
	}
	input := relayInput{Interval: 900}
	if err := decodeStrictJSONBody(http.MaxBytesReader(c.Response(), c.Request().Body, 16<<10), &input); err != nil {
		return echo.NewHTTPError(400, "invalid request")
	}
	input.Name = strings.TrimSpace(input.Name)
	input.URL = strings.TrimRight(strings.TrimSpace(input.URL), "/")
	input.Key = strings.TrimSpace(input.Key)
	input.Model = strings.TrimSpace(input.Model)
	if err := validateRelayURL(c.Request().Context(), input.URL); err != nil {
		return echo.NewHTTPError(400, err.Error())
	}
	if len(input.Key) > 4096 || strings.ContainsAny(input.Key, "\r\n") || input.Name == "" || len(input.Name) > 100 || input.Model == "" || len(input.Model) > 100 || (input.Interval != 0 && (input.Interval < 900 || input.Interval > 2592000)) {
		return echo.NewHTTPError(400, "invalid relay configuration")
	}
	item := &relayTest{ID: uuid.NewString(), UserID: uid, Name: input.Name, URL: input.URL, Key: input.Key, Model: input.Model, Interval: input.Interval}
	s.relayStore.mu.Lock()
	defer s.relayStore.mu.Unlock()
	if err := s.relayStore.load(); err != nil {
		return echo.NewHTTPError(500, "failed to load relay tests")
	}
	var previous *relayTest
	if id := c.Param("id"); id != "" {
		previous = s.relayStore.items[id]
		if previous == nil || previous.UserID != uid {
			return echo.NewHTTPError(404)
		}
		if s.relayStore.running[id] {
			return echo.NewHTTPError(409, "test already running")
		}
		item.ID = id
		if item.Key == "" {
			item.Key = previous.Key
		}
		if item.URL == previous.URL && item.Key == previous.Key && item.Model == previous.Model {
			item.TestedAt = previous.TestedAt
			item.LatencyMS = previous.LatencyMS
			item.FirstTokenMS = previous.FirstTokenMS
			item.TokensPerSecond = previous.TokensPerSecond
			item.InputTokens = previous.InputTokens
			item.OutputTokens = previous.OutputTokens
			item.Score = previous.Score
			item.Error = previous.Error
			item.History = previous.History
		}
	} else {
		count := 0
		for _, saved := range s.relayStore.items {
			if saved.UserID == uid {
				count++
			}
		}
		if count >= 20 {
			return echo.NewHTTPError(400, "maximum 20 relays per user")
		}
	}
	if item.Key == "" {
		return echo.NewHTTPError(400, "API key is required")
	}
	s.relayStore.items[item.ID] = item
	if err := s.relayStore.save(); err != nil {
		if previous != nil {
			s.relayStore.items[item.ID] = previous
		} else {
			delete(s.relayStore.items, item.ID)
		}
		return echo.NewHTTPError(500, "failed to save relay")
	}
	return c.JSON(201, map[string]string{"id": item.ID})
}

func (s *APIV1Service) deleteRelayTest(c echo.Context) error {
	uid, err := s.relayUser(c)
	if err != nil {
		return err
	}
	s.relayStore.mu.Lock()
	defer s.relayStore.mu.Unlock()
	if err := s.relayStore.load(); err != nil {
		return echo.NewHTTPError(500, "failed to load relay tests")
	}
	id := c.Param("id")
	item := s.relayStore.items[id]
	if item == nil || item.UserID != uid {
		return echo.NewHTTPError(404)
	}
	delete(s.relayStore.items, id)
	if err := s.relayStore.save(); err != nil {
		s.relayStore.items[id] = item
		return echo.NewHTTPError(500, "failed to delete relay")
	}
	return c.NoContent(204)
}

func (s *APIV1Service) runRelayTest(c echo.Context) error {
	uid, err := s.relayUser(c)
	if err != nil {
		return err
	}
	if err := s.executeRelayTest(c.Request().Context(), c.Param("id"), uid, false); err != nil {
		return err
	}
	return c.NoContent(204)
}

// StartRelayTests runs scheduled probes until the server context is cancelled.
func (s *APIV1Service) StartRelayTests(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			s.relayStore.mu.Lock()
			var due []relayTest
			if s.relayStore.load() == nil {
				for _, item := range s.relayStore.items {
					if item.Interval > 0 && time.Now().Unix()-item.TestedAt >= item.Interval {
						due = append(due, *item)
					}
				}
			}
			s.relayStore.mu.Unlock()
			for _, item := range due {
				if ctx.Err() != nil {
					return
				}
				_ = s.executeRelayTest(ctx, item.ID, item.UserID, true)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (s *APIV1Service) executeRelayTest(ctx context.Context, id string, uid int32, scheduled bool) error {
	st := s.relayStore
	st.mu.Lock()
	if err := st.load(); err != nil {
		st.mu.Unlock()
		return echo.NewHTTPError(500, "failed to load relay tests")
	}
	item := st.items[id]
	if item == nil || item.UserID != uid {
		st.mu.Unlock()
		return echo.NewHTTPError(404)
	}
	// Recheck after collecting due IDs: a user may have disabled or rescheduled this relay.
	if scheduled && (item.Interval <= 0 || time.Now().Unix()-item.TestedAt < item.Interval) {
		st.mu.Unlock()
		return nil
	}
	if scheduled {
		user, err := s.Store.GetUser(ctx, &store.FindUser{ID: &uid})
		if err != nil {
			st.mu.Unlock()
			return echo.NewHTTPError(500, "failed to check relay owner")
		}
		if user == nil {
			delete(st.items, id)
			if err := st.save(); err != nil {
				st.items[id] = item
				st.mu.Unlock()
				return echo.NewHTTPError(500, "failed to remove orphan relay")
			}
			st.mu.Unlock()
			return nil
		}
	}
	if st.running[id] {
		st.mu.Unlock()
		return echo.NewHTTPError(409, "test already running")
	}
	if len(st.running) >= 3 || (item.Error == "" && time.Now().Unix()-item.TestedAt < 60) {
		st.mu.Unlock()
		return echo.NewHTTPError(429, "please wait before testing again")
	}
	st.running[id] = true
	result := *item
	st.mu.Unlock()
	probeRelay(ctx, &result)
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.running, id)
	if st.items[id] != nil {
		old := st.items[id]
		result.recordScore(old)
		st.items[id] = &result
		if err := st.save(); err != nil {
			st.items[id] = old
			return echo.NewHTTPError(500, "failed to save result")
		}
	}
	return nil
}

func probeRelay(ctx context.Context, result *relayTest) {
	client := newRelayHTTPClient()
	defer client.CloseIdleConnections()
	probeRelayWithClient(ctx, result, client)
}

func probeRelayWithClient(ctx context.Context, result *relayTest, client *http.Client) {
	defer func() { result.TestedAt = time.Now().Unix() }()
	result.LatencyMS = 0
	result.FirstTokenMS = 0
	result.TokensPerSecond = 0
	result.OutputTokens = 0
	result.InputTokens = 0
	result.Score = 0
	result.Error = "test failed"
	payload, _ := json.Marshal(map[string]any{"model": result.Model, "input": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Count from 1 to 3."}}}}, "stream": true, "store": false, "max_output_tokens": 32})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, result.URL+"/responses", bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+result.Key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		result.Error = "network request failed"
		return
	}
	defer resp.Body.Close()
	result.LatencyMS = time.Since(start).Milliseconds()
	if resp.StatusCode != 200 {
		result.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return
	}
	var first, last time.Time
	var reasoningTokens int
	var completed bool
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 2<<20))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var event struct {
			Type     string `json:"type"`
			Delta    string `json:"delta"`
			Response struct {
				Usage struct {
					OutputTokens int `json:"output_tokens"`
					InputTokens  int `json:"input_tokens"`
					Details      struct {
						ReasoningTokens int `json:"reasoning_tokens"`
					} `json:"output_tokens_details"`
				} `json:"usage"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &event) != nil {
			continue
		}
		if event.Type == "response.output_text.delta" && event.Delta != "" {
			last = time.Now()
			if first.IsZero() {
				first = last
				result.FirstTokenMS = first.Sub(start).Milliseconds()
			}
		}
		if event.Type == "response.completed" || event.Type == "response.failed" || event.Type == "response.incomplete" {
			result.OutputTokens = event.Response.Usage.OutputTokens
			result.InputTokens = event.Response.Usage.InputTokens
			reasoningTokens = event.Response.Usage.Details.ReasoningTokens
		}
		if event.Type == "error" || event.Type == "response.failed" || event.Type == "response.incomplete" {
			result.Error = "upstream response failed or token limit reached"
			return
		}
		if event.Type == "response.completed" {
			completed = true
			break
		}
	}
	if !completed || first.IsZero() || result.OutputTokens <= reasoningTokens || reasoningTokens < 0 {
		result.Error = "incomplete response or missing token usage"
		return
	}
	// End-to-end throughput includes the wait for the first chunk and works even
	// when a relay buffers the entire text into a single chunk.
	elapsed := last.Sub(start)
	if elapsed <= 0 {
		elapsed = time.Nanosecond
	}
	result.TokensPerSecond = float64(result.OutputTokens-reasoningTokens) / elapsed.Seconds()
	// 40 points for time to first token, 60 for output throughput.
	result.Score = 40/(1+float64(result.FirstTokenMS)/1000) + 60*result.TokensPerSecond/(result.TokensPerSecond+30)
	result.Error = ""
}
