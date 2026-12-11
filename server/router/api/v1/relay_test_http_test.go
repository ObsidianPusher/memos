package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
	"github.com/usememos/memos/store"
)

func TestRelayProbe(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		ending  string
		success bool
	}{
		{"success", 200, `{"type":"response.completed","response":{"usage":{"input_tokens":20,"output_tokens":12,"output_tokens_details":{"reasoning_tokens":2}}}}`, true},
		{"missing usage", 200, `{"type":"response.completed"}`, false},
		{"truncated", 200, "", false},
		{"token limit", 200, `{"type":"response.incomplete"}`, false},
		{"HTTP failure", 401, "secret-upstream-body", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/responses", r.URL.Path)
				require.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
				var body map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				require.Equal(t, float64(32), body["max_output_tokens"])
				require.Equal(t, false, body["store"])
				require.NotContains(t, body, "instructions")
				encoded, err := json.Marshal(body["input"])
				require.NoError(t, err)
				require.Contains(t, string(encoded), "1 to 3")
				require.IsType(t, []any{}, body["input"])
				w.WriteHeader(tt.status)
				if tt.status != 200 {
					fmt.Fprint(w, tt.ending)
					return
				}
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"1\"}\n\n")
				w.(http.Flusher).Flush()
				time.Sleep(20 * time.Millisecond)
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"2\"}\n\n")
				fmt.Fprintf(w, "data: %s\n\n", tt.ending)
			}))
			defer upstream.Close()
			result := relayTest{URL: upstream.URL, Key: "test-key", Model: "test-model", Score: 99, TokensPerSecond: 99}
			probeRelayWithClient(context.Background(), &result, upstream.Client())
			if tt.success {
				require.Empty(t, result.Error)
				require.Equal(t, 20, result.InputTokens)
				require.Equal(t, 12, result.OutputTokens)
				require.Greater(t, result.TokensPerSecond, float64(0))
				require.Greater(t, result.Score, float64(0))
				require.LessOrEqual(t, result.Score, float64(100))
			} else {
				require.NotEmpty(t, result.Error)
				require.NotContains(t, result.Error, "secret-upstream-body")
				require.Zero(t, result.Score)
				require.Zero(t, result.TokensPerSecond)
			}
		})
	}
}

func TestRelayStorePersistenceAndFailedLoadRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relays.json")
	require.NoError(t, os.WriteFile(path, []byte("invalid"), 0600))
	st := newRelayTestStore(path)
	require.Error(t, st.load())
	require.NoError(t, os.WriteFile(path, []byte("[]"), 0600))
	require.NoError(t, st.load())
	st.items["test"] = &relayTest{ID: "test", UserID: 7, Key: "test-key", Interval: 3600}
	require.NoError(t, st.save())
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	reloaded := newRelayTestStore(path)
	require.NoError(t, reloaded.load())
	require.Equal(t, "test-key", reloaded.items["test"].Key)
	require.Equal(t, int64(3600), reloaded.items["test"].Interval)
}

func TestRelayRoutesRequireAuthentication(t *testing.T) {
	s := &APIV1Service{}
	for _, handler := range []echo.HandlerFunc{s.listRelayTests, s.createRelayTest, s.deleteRelayTest, s.runRelayTest, s.listRelayModels, s.getRelayKey} {
		c := echo.New().NewContext(httptest.NewRequest("POST", "/", nil), httptest.NewRecorder())
		err := handler(c)
		var httpErr *echo.HTTPError
		require.ErrorAs(t, err, &httpErr)
		require.Equal(t, http.StatusUnauthorized, httpErr.Code)
	}
}

func TestRelayOwnershipAndDuplicateTest(t *testing.T) {
	st := newRelayTestStore(filepath.Join(t.TempDir(), "relays.json"))
	st.items["test"] = &relayTest{ID: "test", UserID: 7}
	st.loaded = true
	s := &APIV1Service{relayStore: st}
	err := s.executeRelayTest(context.Background(), "test", 8, false)
	var httpErr *echo.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusNotFound, httpErr.Code)
	st.running["test"] = true
	err = s.executeRelayTest(context.Background(), "test", 7, false)
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusConflict, httpErr.Code)
	delete(st.running, "test")
	st.items["test"].TestedAt = time.Now().Unix()
	err = s.executeRelayTest(context.Background(), "test", 7, false)
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusTooManyRequests, httpErr.Code)
	// Failed probes can be retried immediately, even repeatedly.
	st.items["test"].Error = "network request failed"
	st.items["test"].URL = ":invalid"
	// Failure bypasses only the cooldown, never the concurrency guards.
	st.running["test"] = true
	err = s.executeRelayTest(context.Background(), "test", 7, false)
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusConflict, httpErr.Code)
	delete(st.running, "test")
	for _, id := range []string{"one", "two", "three"} {
		st.running[id] = true
	}
	err = s.executeRelayTest(context.Background(), "test", 7, false)
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusTooManyRequests, httpErr.Code)
	clear(st.running)
	for range 2 {
		require.NoError(t, s.executeRelayTest(context.Background(), "test", 7, false))
		require.NotEmpty(t, st.items["test"].Error)
	}
	var samples int64
	for _, sample := range st.items["test"].History {
		samples += sample.count()
	}
	require.Equal(t, int64(3), samples) // Legacy result plus two failed probes.
	last10, week := st.items["test"].averageScores(time.Now().Unix())
	require.Zero(t, *last10)
	require.Zero(t, *week)
	// A stale scheduler snapshot must not generate after scheduling is disabled or delayed.
	st.items["test"].Interval = 0
	require.NoError(t, s.executeRelayTest(context.Background(), "test", 7, true))
	st.items["test"].Interval = 3600
	require.NoError(t, s.executeRelayTest(context.Background(), "test", 7, true))
}

func TestRelayKeyOnlyReturnedToOwner(t *testing.T) {
	s, ctx, user := testAPI(t)
	token, err := GenerateAccessToken(user.Username, user.ID, time.Time{}, []byte(s.Secret))
	require.NoError(t, err)
	require.NoError(t, s.UpsertAccessTokenToStore(ctx, user, token, "test"))
	s.relayStore = newRelayTestStore(filepath.Join(t.TempDir(), "relays.json"))
	s.relayStore.loaded = true
	s.relayStore.items["mine"] = &relayTest{ID: "mine", UserID: user.ID, Key: "stored-token"}
	s.relayStore.items["other"] = &relayTest{ID: "other", UserID: user.ID + 1, Key: "other-token"}
	s.relayStore.items["mine"].TestedAt = time.Now().Unix()
	s.relayStore.items["mine"].Score = 70
	s.relayStore.items["mine"].History = []relayScore{
		{TestedAt: time.Now().Unix() - 60, Score: 0},
		{TestedAt: time.Now().Unix(), Score: 70},
	}
	request := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	require.NoError(t, s.listRelayTests(echo.New().NewContext(request, recorder)))
	var listing struct {
		Relays []map[string]any `json:"relays"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &listing))
	require.Len(t, listing.Relays, 1)
	require.Equal(t, 35.0, listing.Relays[0]["last_10_average_score"])
	require.Equal(t, 35.0, listing.Relays[0]["week_average_score"])
	require.NotContains(t, listing.Relays[0], "history")
	require.NotContains(t, listing.Relays[0], "key")
	for _, id := range []string{"mine", "other", "missing"} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
		request.Header.Set("Authorization", "Bearer "+token)
		c := echo.New().NewContext(request, recorder)
		c.SetParamNames("id")
		c.SetParamValues(id)
		err := s.getRelayKey(c)
		require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
		if id == "mine" {
			require.NoError(t, err)
			require.JSONEq(t, `{"key":"stored-token"}`, recorder.Body.String())
		} else {
			var httpErr *echo.HTTPError
			require.ErrorAs(t, err, &httpErr)
			require.Equal(t, http.StatusNotFound, httpErr.Code)
			require.Empty(t, recorder.Body.String())
		}
	}
}

func TestRelayClientRejectsPrivateTargetsAndRedirects(t *testing.T) {
	for _, address := range []string{"https://127.0.0.1/v1", "https://localhost/v1", "http://8.8.8.8/v1", "https://8.8.8.8/v1?key=secret"} {
		require.Error(t, validateRelayURL(context.Background(), address))
	}
	client := newRelayHTTPClient()
	defer client.CloseIdleConnections()
	_, err := client.Get("http://127.0.0.1:1234")
	require.Error(t, err)
	require.ErrorIs(t, client.CheckRedirect(nil, nil), http.ErrUseLastResponse)
}

func TestRelaySingleChunkReportsEndToEndSpeed(t *testing.T) {
	client := &http.Client{Transport: relayRoundTripper(func(*http.Request) (*http.Response, error) {
		time.Sleep(50 * time.Millisecond)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"123\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"output_tokens\":3}}}\n\n"))}, nil
	})}
	result := relayTest{URL: "https://example.com/v1"}
	probeRelayWithClient(context.Background(), &result, client)
	require.Empty(t, result.Error)
	require.Greater(t, result.TokensPerSecond, float64(0))
	require.LessOrEqual(t, result.TokensPerSecond, float64(60))
	require.Greater(t, result.Score, float64(40))
}

type relayRoundTripper func(*http.Request) (*http.Response, error)

func TestRelayDeletedAccountAndLookupFailureDoNotGenerate(t *testing.T) {
	for _, databaseFailure := range []bool{false, true} {
		t.Run(fmt.Sprintf("databaseFailure=%v", databaseFailure), func(t *testing.T) {
			s, ctx, user := testAPI(t)
			st := newRelayTestStore(filepath.Join(t.TempDir(), "relays.json"))
			st.loaded = true
			st.items["relay"] = &relayTest{ID: "relay", UserID: user.ID, Interval: 900, Key: "orphan-key", URL: "https://must-not-be-requested.invalid/v1"}
			s.relayStore = st
			if databaseFailure {
				_, err := s.Store.GetDriver().GetDB().ExecContext(ctx, "ALTER TABLE user RENAME TO unavailable_user")
				require.NoError(t, err)
			} else {
				require.NoError(t, s.Store.DeleteUser(ctx, &store.DeleteUser{ID: user.ID}))
			}
			err := s.executeRelayTest(ctx, "relay", user.ID, true)
			if databaseFailure {
				require.Error(t, err)
				require.Zero(t, st.items["relay"].TestedAt)
			} else {
				require.NoError(t, err)
				require.Empty(t, st.items)
				reloaded := newRelayTestStore(st.path)
				require.NoError(t, reloaded.load())
				require.Empty(t, reloaded.items)
			}
			require.Empty(t, st.running)
		})
	}
}

func TestRelayMultiTokenFirstChunkUsesEndToEndSpeed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Most generation happens before the first chunk becomes visible.
		time.Sleep(100 * time.Millisecond)
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"1 2 3 4 5 6 7\"}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(20 * time.Millisecond)
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"8\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"output_tokens\":16}}}\n\n")
	}))
	defer upstream.Close()
	result := relayTest{URL: upstream.URL}
	probeRelayWithClient(context.Background(), &result, upstream.Client())
	require.Empty(t, result.Error)
	require.Greater(t, result.TokensPerSecond, float64(0))
	require.LessOrEqual(t, result.TokensPerSecond, float64(16)/0.12)
}

func (f relayRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRelayScoreHistoryWindowsAndPersistence(t *testing.T) {
	now := time.Now().Unix()
	previous := &relayTest{ID: "test", TestedAt: now - 8*86400, Score: 80}
	result := &relayTest{ID: "test", TestedAt: now, Score: 0, Error: "failed"}
	result.recordScore(previous)
	last10, week := result.averageScores(now)
	require.Equal(t, 40.0, *last10)
	require.Zero(t, *week)
	for i := range 10 {
		previous = result
		result = &relayTest{ID: "test", TestedAt: now + int64(i+1), Score: 60}
		result.recordScore(previous)
	}
	last10, week = result.averageScores(now + 10)
	require.Equal(t, 60.0, *last10)
	require.InDelta(t, 600.0/11, *week, 0.0001)
	require.Len(t, result.History, 11)
	st := newRelayTestStore(filepath.Join(t.TempDir(), "relays.json"))
	st.items["test"] = result
	require.NoError(t, st.save())
	loaded := newRelayTestStore(st.path)
	require.NoError(t, loaded.load())
	last10, week = loaded.items["test"].averageScores(now + 10)
	require.Equal(t, 60.0, *last10)
	require.InDelta(t, 600.0/11, *week, 0.0001)
	_, week = result.averageScores(now + 8*86400)
	require.Nil(t, week)
}

func TestRelayScoreAveragesEmptyLegacyAndWeekBoundary(t *testing.T) {
	now := time.Now().Unix()
	empty := &relayTest{}
	last10, week := empty.averageScores(now)
	require.Nil(t, last10)
	require.Nil(t, week)
	legacy := &relayTest{TestedAt: now, Score: 75}
	last10, week = legacy.averageScores(now)
	require.Equal(t, 75.0, *last10)
	require.Equal(t, 75.0, *week)
	item := &relayTest{History: []relayScore{
		{TestedAt: now - 7*86400 - 1, Score: 100},
		{TestedAt: now - 7*86400, Score: 20},
		{TestedAt: now, Score: 40},
	}}
	last10, week = item.averageScores(now)
	require.InDelta(t, 160.0/3, *last10, 0.0001)
	require.Equal(t, 30.0, *week)
}

func TestRelayRepeatedFailuresInSameSecondStayCompactAndCounted(t *testing.T) {
	now := time.Now().Unix()
	item := &relayTest{}
	for i := 0; i < 100; i++ {
		next := &relayTest{TestedAt: now, Score: 0}
		next.recordScore(item)
		item = next
	}
	require.LessOrEqual(t, len(item.History), 2)
	next := &relayTest{TestedAt: now, Score: 100}
	next.recordScore(item)
	last, week := next.averageScores(now)
	require.InDelta(t, 10, *last, 0.0001)
	require.InDelta(t, 100.0/101, *week, 0.0001)
}
